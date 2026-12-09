package main

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

// WhatsApp stops accepting "delete for everyone" about two and a half days after sending.
const revokeWindow = 60 * time.Hour

type msgReq struct {
	Chat     string   `json:"chat"`
	ID       string   `json:"id"`
	Text     string   `json:"text"`
	Everyone bool     `json:"everyone"`
	On       bool     `json:"on"`
	To       []string `json:"to"`
}

func (a *App) loadMsg(w http.ResponseWriter, r *http.Request) (*msgReq, *Msg, types.JID, bool) {
	var req msgReq
	if err := readJSON(r, &req); err != nil {
		fail(w, 400, err)
		return nil, nil, types.EmptyJID, false
	}
	m, err := a.db.GetMsg(req.Chat, req.ID)
	if err != nil {
		fail(w, 404, errors.New("message not found"))
		return nil, nil, types.EmptyJID, false
	}
	chat, err := types.ParseJID(m.Chat)
	if err != nil {
		fail(w, 400, err)
		return nil, nil, types.EmptyJID, false
	}
	return &req, m, chat, true
}

// keySender is the sender to put in a message key: empty for our own messages, the author otherwise.
func keySender(m *Msg) types.JID {
	if m.FromMe {
		return types.EmptyJID
	}
	j, _ := types.ParseJID(m.Sender)
	return j
}

// msgPatch builds the app state entry WhatsApp uses for per-message settings such as stars and
// "delete for me". The last index field names the author only for other people's messages in groups.
func msgPatch(chat types.JID, m *Msg, index string, version int32, value *waSyncAction.SyncActionValue) appstate.PatchInfo {
	fromMe, who := "0", "0"
	if m.FromMe {
		fromMe = "1"
	} else if chat.Server == types.GroupServer {
		who = m.Sender
	}
	return appstate.PatchInfo{Type: appstate.WAPatchRegularHigh, Mutations: []appstate.MutationInfo{{
		Index: []string{index, chat.String(), m.ID, fromMe, who}, Version: version, Value: value,
	}}}
}

func (a *App) apiDelete(w http.ResponseWriter, r *http.Request) {
	req, m, chat, ok := a.loadMsg(w, r)
	if !ok {
		return
	}
	if req.Everyone {
		if !m.FromMe && (chat.Server != types.GroupServer || a.db.ChatInt(m.Chat, "admin") == 0) {
			fail(w, 403, errors.New("only your own messages can be deleted for everyone"))
			return
		}
		if m.FromMe && time.Since(time.Unix(m.TS, 0)) > revokeWindow {
			fail(w, 400, errors.New("this message is too old to delete for everyone"))
			return
		}
		if _, err := a.cli.SendMessage(a.ctx, chat, a.cli.BuildRevoke(chat, keySender(m), m.ID)); err != nil {
			fail(w, 502, err)
			return
		}
		a.db.MarkDeleted(m.Chat, m.ID)
		a.db.RefreshPreview(m.Chat)
		a.pushMsg(m.Chat, m.ID)
		a.hub.Send(map[string]any{"t": "chats"})
		writeJSON(w, map[string]bool{"ok": true})
		return
	}
	patch := msgPatch(chat, m, appstate.IndexDeleteMessageForMe, 3, &waSyncAction.SyncActionValue{
		DeleteMessageForMeAction: &waSyncAction.DeleteMessageForMeAction{
			DeleteMedia: proto.Bool(true), MessageTimestamp: proto.Int64(m.TS),
		},
	})
	if err := a.cli.SendAppState(a.ctx, patch); err != nil {
		fail(w, 502, err)
		return
	}
	a.forget(m)
	writeJSON(w, map[string]bool{"ok": true})
}

// forget removes a message from this computer, its downloaded file included.
func (a *App) forget(m *Msg) {
	os.Remove(a.cachePath(m))
	a.db.RemoveMsg(m.Chat, m.ID)
	a.db.RefreshPreview(m.Chat)
	a.hub.Send(map[string]any{"t": "gone", "chat": m.Chat, "id": m.ID})
	a.hub.Send(map[string]any{"t": "chats"})
}

func (a *App) apiEdit(w http.ResponseWriter, r *http.Request) {
	req, m, chat, ok := a.loadMsg(w, r)
	if !ok {
		return
	}
	if !m.FromMe || m.Kind != "text" || m.Deleted {
		fail(w, 400, errors.New("only your own text messages can be edited"))
		return
	}
	if time.Since(time.Unix(m.TS, 0)) > whatsmeow.EditWindow {
		fail(w, 400, errors.New("messages can only be edited for 20 minutes after sending"))
		return
	}
	if strings.TrimSpace(req.Text) == "" {
		fail(w, 400, errors.New("text required"))
		return
	}
	content := a.textMessage(chat, req.Text, m.QuoteID)
	if _, err := a.cli.SendMessage(a.ctx, chat, a.cli.BuildEdit(chat, m.ID, content)); err != nil {
		fail(w, 502, err)
		return
	}
	_, text, _ := describe(content)
	a.db.EditText(m.Chat, m.ID, text)
	a.db.RefreshPreview(m.Chat)
	a.pushMsg(m.Chat, m.ID)
	a.hub.Send(map[string]any{"t": "chats"})
	writeJSON(w, map[string]bool{"ok": true})
}

func (a *App) apiStar(w http.ResponseWriter, r *http.Request) {
	req, m, chat, ok := a.loadMsg(w, r)
	if !ok {
		return
	}
	patch := msgPatch(chat, m, appstate.IndexStar, 2, &waSyncAction.SyncActionValue{
		StarAction: &waSyncAction.StarAction{Starred: proto.Bool(req.On)},
	})
	if err := a.cli.SendAppState(a.ctx, patch); err != nil {
		fail(w, 502, err)
		return
	}
	a.db.SetStarred(m.Chat, m.ID, req.On)
	a.pushMsg(m.Chat, m.ID)
	writeJSON(w, map[string]bool{"ok": true})
}

func (a *App) apiStarred(w http.ResponseWriter, r *http.Request) {
	msgs, err := a.db.StarredMsgs(300)
	if err != nil {
		fail(w, 500, err)
		return
	}
	for _, m := range msgs {
		a.decorate(m)
		m.Thumb = nil // the list shows text only
	}
	if msgs == nil {
		msgs = []*Msg{}
	}
	writeJSON(w, msgs)
}

// forwardCopy makes the message to send when forwarding: the same content, attachments reused as they are,
// marked as forwarded. Polls and anything this app can't show aren't forwarded.
func forwardCopy(raw []byte) *waE2E.Message {
	var src waE2E.Message
	if proto.Unmarshal(raw, &src) != nil {
		return nil
	}
	m := proto.Clone(unwrapChild(&src)).(*waE2E.Message)
	_, _, old := describe(m)
	ci := &waE2E.ContextInfo{IsForwarded: proto.Bool(true), ForwardingScore: proto.Uint32(old.GetForwardingScore() + 1)}
	switch {
	case m.Conversation != nil:
		return &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: m.Conversation, ContextInfo: ci}}
	case m.ExtendedTextMessage != nil:
		return &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text: m.ExtendedTextMessage.Text, MatchedText: m.ExtendedTextMessage.MatchedText,
			Title: m.ExtendedTextMessage.Title, Description: m.ExtendedTextMessage.Description,
			JPEGThumbnail: m.ExtendedTextMessage.JPEGThumbnail, ContextInfo: ci,
		}}
	case m.ImageMessage != nil:
		m.ImageMessage.ContextInfo = ci
		return &waE2E.Message{ImageMessage: m.ImageMessage}
	case m.VideoMessage != nil:
		m.VideoMessage.ContextInfo = ci
		return &waE2E.Message{VideoMessage: m.VideoMessage}
	case m.PtvMessage != nil:
		m.PtvMessage.ContextInfo = ci
		return &waE2E.Message{VideoMessage: m.PtvMessage}
	case m.AudioMessage != nil:
		m.AudioMessage.ContextInfo = ci
		return &waE2E.Message{AudioMessage: m.AudioMessage}
	case m.DocumentMessage != nil:
		m.DocumentMessage.ContextInfo = ci
		return &waE2E.Message{DocumentMessage: m.DocumentMessage}
	case m.StickerMessage != nil:
		m.StickerMessage.ContextInfo = ci
		return &waE2E.Message{StickerMessage: m.StickerMessage}
	case m.LocationMessage != nil:
		m.LocationMessage.ContextInfo = ci
		return &waE2E.Message{LocationMessage: m.LocationMessage}
	case m.ContactMessage != nil:
		m.ContactMessage.ContextInfo = ci
		return &waE2E.Message{ContactMessage: m.ContactMessage}
	}
	return nil
}

func (a *App) apiForward(w http.ResponseWriter, r *http.Request) {
	req, m, _, ok := a.loadMsg(w, r)
	if !ok {
		return
	}
	if m.Deleted || len(m.Raw) == 0 || forwardCopy(m.Raw) == nil {
		fail(w, 400, errors.New("this message can't be forwarded"))
		return
	}
	if len(req.To) == 0 || len(req.To) > 5 {
		fail(w, 400, errors.New("pick up to 5 chats"))
		return
	}
	src := a.cachePath(m)
	var failed []string
	for _, to := range req.To {
		jid, err := types.ParseJID(to)
		if err != nil {
			failed = append(failed, to)
			continue
		}
		msg := forwardCopy(m.Raw)
		if exp := a.db.ChatInt(a.toPN(jid).String(), "ephemeral"); exp > 0 {
			_, _, ci := describe(msg)
			if ci != nil {
				ci.Expiration = proto.Uint32(uint32(exp))
			}
		}
		rec, err := a.deliver(jid, msg)
		if err != nil {
			logf("forward to %s: %v", to, err)
			failed = append(failed, to)
			continue
		}
		// The file is already here; copy it so the forwarded bubble shows without downloading it again.
		if data, err := os.ReadFile(src); err == nil {
			dst := a.cachePath(rec)
			if os.MkdirAll(filepath.Dir(dst), 0o755) == nil {
				os.WriteFile(dst, data, 0o644)
			}
		}
	}
	if len(failed) == len(req.To) {
		fail(w, 502, errors.New("not forwarded"))
		return
	}
	writeJSON(w, map[string]any{"ok": true, "failed": failed})
}

// apiChatAction does what the chat list's menu offers. Each change goes through WhatsApp's settings sync,
// so the phone and other linked devices follow.
func (a *App) apiChatAction(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Chat    string `json:"chat"`
		Action  string `json:"action"`
		Seconds int64  `json:"seconds"` // mute length; 0 mutes until unmuted
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, 400, err)
		return
	}
	jid, err := types.ParseJID(req.Chat)
	if err != nil {
		fail(w, 400, err)
		return
	}
	lastTS := time.Now()
	var lastKey *waCommon.MessageKey
	if last, err := a.db.LastMsg(req.Chat); err == nil {
		lastTS = time.Unix(last.TS, 0)
		lastKey = a.cli.BuildMessageKey(jid, keySender(last), last.ID)
	}
	var patch appstate.PatchInfo
	var local func()
	switch req.Action {
	case "pin", "unpin":
		on := req.Action == "pin"
		patch = appstate.BuildPin(jid, on)
		local = func() { a.db.SetChatField(req.Chat, "pinned", on) }
	case "mute":
		patch = appstate.BuildMute(jid, true, time.Duration(req.Seconds)*time.Second)
		until := int64(math.MaxInt64)
		if req.Seconds > 0 {
			until = time.Now().Unix() + req.Seconds
		}
		local = func() { a.db.SetChatField(req.Chat, "muted_until", until) }
	case "unmute":
		patch = appstate.BuildMute(jid, false, 0)
		local = func() { a.db.SetChatField(req.Chat, "muted_until", 0) }
	case "archive", "unarchive":
		on := req.Action == "archive"
		patch = appstate.BuildArchive(jid, on, lastTS, lastKey)
		local = func() {
			a.db.SetChatField(req.Chat, "archived", on)
			if on {
				a.db.SetChatField(req.Chat, "pinned", false) // as on the phone, archiving unpins
			}
		}
	case "unread":
		patch = appstate.BuildMarkChatAsRead(jid, false, lastTS, lastKey)
		local = func() {
			if n, _ := a.db.ChatUnread(req.Chat); n == 0 {
				a.db.SetChatField(req.Chat, "unread", 1)
			}
		}
	case "read":
		patch = appstate.BuildMarkChatAsRead(jid, true, lastTS, lastKey)
		local = func() {
			if n, _ := a.db.ChatUnread(req.Chat); n > 0 {
				ids, senders, _ := a.db.LatestIncoming(req.Chat, min(n, 100))
				go a.sendRead(jid, ids, senders)
			}
			a.db.SetChatField(req.Chat, "unread", 0)
		}
	case "delete":
		patch = appstate.BuildDeleteChat(jid, lastTS, lastKey, true)
		local = func() { a.db.DeleteChat(req.Chat) }
	default:
		fail(w, 400, errors.New("unknown action"))
		return
	}
	if err := a.cli.SendAppState(a.ctx, patch); err != nil {
		fail(w, 502, err)
		return
	}
	local()
	a.hub.Send(map[string]any{"t": "chats"})
	writeJSON(w, map[string]bool{"ok": true})
}

// onSyncedAction applies message and chat changes made on the phone or another linked device.
func (a *App) onSyncedAction(raw any) bool {
	switch evt := raw.(type) {
	case *events.Star:
		chat := a.toPN(evt.ChatJID).String()
		if changed, _ := a.db.SetStarred(chat, evt.MessageID, evt.Action.GetStarred()); changed {
			a.pushMsg(chat, evt.MessageID)
		}
	case *events.DeleteForMe:
		if m, err := a.db.GetMsg(a.toPN(evt.ChatJID).String(), evt.MessageID); err == nil {
			a.forget(m)
		}
	case *events.ClearChat:
		chat := a.toPN(evt.JID).String()
		a.db.ClearChat(chat)
		a.hub.Send(map[string]any{"t": "expired", "chats": []string{chat}})
		a.hub.Send(map[string]any{"t": "chats"})
	case *events.DeleteChat:
		chat := a.toPN(evt.JID).String()
		a.db.DeleteChat(chat)
		a.hub.Send(map[string]any{"t": "chat_gone", "chat": chat})
		a.hub.Send(map[string]any{"t": "chats"})
	default:
		return false
	}
	return true
}

type infoPerson struct {
	JID   string `json:"jid"`
	Name  string `json:"name"`
	Phone string `json:"phone,omitempty"`
	Admin bool   `json:"admin,omitempty"`
	Me    bool   `json:"me,omitempty"`
}

// apiInfo is what the chat header opens: about and number for a person, description and members for a group.
func (a *App) apiInfo(w http.ResponseWriter, r *http.Request) {
	jid, err := types.ParseJID(r.URL.Query().Get("chat"))
	if err != nil {
		fail(w, 400, err)
		return
	}
	chat := jid.String()
	out := map[string]any{"jid": chat, "ephemeral": a.db.ChatInt(chat, "ephemeral")}
	if jid.Server == types.GroupServer {
		g, err := a.cli.GetGroupInfo(a.ctx, jid)
		if err != nil {
			fail(w, 502, err)
			return
		}
		a.saveGroupInfo(g)
		out["group"] = true
		out["name"] = g.Name
		out["topic"] = g.Topic
		if !g.GroupCreated.IsZero() {
			out["created"] = g.GroupCreated.Unix()
		}
		out["announce"] = g.IsAnnounce
		var people []infoPerson
		me := false
		for _, p := range g.Participants {
			pj := a.toPN(p.JID)
			if !p.PhoneNumber.IsEmpty() {
				pj = p.PhoneNumber.ToNonAD()
			}
			self := a.cli.Store.ID != nil && pj.User == a.cli.Store.ID.User
			me = me || self
			ip := infoPerson{JID: pj.String(), Name: strings.TrimPrefix(a.displayName(pj, ""), "~"),
				Admin: p.IsAdmin || p.IsSuperAdmin, Me: self}
			if pj.Server == types.DefaultUserServer {
				ip.Phone = "+" + pj.User
			}
			people = append(people, ip)
		}
		sortPeople(people)
		out["members"] = people
		out["member"] = me
		out["admin"] = a.db.ChatInt(chat, "admin") == 1
		out["locked"] = g.IsLocked
		writeJSON(w, out)
		return
	}
	out["name"] = strings.TrimPrefix(a.displayName(jid, ""), "~")
	if jid.Server == types.DefaultUserServer {
		out["phone"] = "+" + jid.User
		if info, err := a.cli.GetUserInfo(a.ctx, []types.JID{jid}); err == nil {
			out["about"] = info[jid].Status
		}
		if bl, err := a.cli.GetBlocklist(a.ctx, ""); err == nil && bl != nil {
			blocked := bl.IsBlocked(jid)
			if lid, err := a.cli.Store.LIDs.GetLIDForPN(a.ctx, jid); err == nil && !lid.IsEmpty() {
				blocked = blocked || bl.IsBlocked(lid)
			}
			out["blocked"] = blocked
		}
	}
	writeJSON(w, out)
}

// sortPeople puts the user first, then admins, then everyone by name, as WhatsApp lists members.
func sortPeople(p []infoPerson) {
	rank := func(x infoPerson) int {
		switch {
		case x.Me:
			return 0
		case x.Admin:
			return 1
		}
		return 2
	}
	for i := 1; i < len(p); i++ {
		for j := i; j > 0; j-- {
			a, b := p[j-1], p[j]
			if rank(a) < rank(b) || (rank(a) == rank(b) && strings.ToLower(a.Name) <= strings.ToLower(b.Name)) {
				break
			}
			p[j-1], p[j] = b, a
		}
	}
}

func (a *App) apiBlock(w http.ResponseWriter, r *http.Request) {
	var req msgReq
	if err := readJSON(r, &req); err != nil {
		fail(w, 400, err)
		return
	}
	jid, err := types.ParseJID(req.Chat)
	if err != nil || jid.Server != types.DefaultUserServer {
		fail(w, 400, errors.New("only people can be blocked"))
		return
	}
	action := events.BlocklistChangeActionUnblock
	if req.On {
		action = events.BlocklistChangeActionBlock
	}
	if _, err := a.cli.UpdateBlocklist(a.ctx, jid, action, ""); err != nil {
		fail(w, 502, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (a *App) apiDisappearing(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Chat    string `json:"chat"`
		Seconds uint32 `json:"seconds"`
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, 400, err)
		return
	}
	jid, err := types.ParseJID(req.Chat)
	if err != nil {
		fail(w, 400, err)
		return
	}
	switch req.Seconds {
	case 0, 86400, 7 * 86400, 90 * 86400:
	default:
		fail(w, 400, errors.New("pick off, 24 hours, 7 days or 90 days"))
		return
	}
	if err := a.cli.SetDisappearingTimer(a.ctx, jid, time.Duration(req.Seconds)*time.Second, time.Now()); err != nil {
		fail(w, 502, err)
		return
	}
	a.db.SetChatField(jid.String(), "ephemeral", req.Seconds)
	if jid.Server != types.GroupServer { // groups get their notice from the group event
		a.addNotice(jid.String(), "timer-"+time.Now().Format("20060102150405"), time.Now().Unix(), ephemeralText(req.Seconds))
		a.hub.Send(map[string]any{"t": "chats"})
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// WhatsApp's own limits, so a long name fails here with a clear reason instead of at the server.
const (
	maxGroupName  = 100
	maxGroupTopic = 2048
)

func groupJID(s string) (types.JID, error) {
	jid, err := types.ParseJID(s)
	if err != nil || jid.Server != types.GroupServer {
		return types.EmptyJID, errors.New("not a group")
	}
	return jid, nil
}

// groupEditErr explains the refusal people hit most: the group lets only admins edit its info.
func groupEditErr(w http.ResponseWriter, err error) {
	if errors.Is(err, whatsmeow.ErrIQForbidden) || errors.Is(err, whatsmeow.ErrIQNotAuthorized) {
		fail(w, 403, errors.New("only admins can edit this group's info"))
		return
	}
	fail(w, 502, err)
}

// apiGroupEdit changes a group's name or description; either field may be left out.
func (a *App) apiGroupEdit(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Chat  string  `json:"chat"`
		Name  *string `json:"name"`
		Topic *string `json:"topic"`
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, 400, err)
		return
	}
	jid, err := groupJID(req.Chat)
	if err != nil {
		fail(w, 400, err)
		return
	}
	if req.Name != nil {
		name := strings.TrimSpace(*req.Name)
		if name == "" || utf8.RuneCountInString(name) > maxGroupName {
			fail(w, 400, fmt.Errorf("a group name is 1 to %d characters", maxGroupName))
			return
		}
		if err := a.cli.SetGroupName(a.ctx, jid, name); err != nil {
			groupEditErr(w, err)
			return
		}
		a.setChatName(jid, name)
	}
	if req.Topic != nil {
		topic := strings.TrimSpace(*req.Topic)
		if utf8.RuneCountInString(topic) > maxGroupTopic {
			fail(w, 400, fmt.Errorf("a description stops at %d characters", maxGroupTopic))
			return
		}
		if err := a.cli.SetGroupTopic(a.ctx, jid, "", "", topic); err != nil {
			groupEditErr(w, err)
			return
		}
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// apiGroupPhoto sets a group's picture from the JPEG in the body, or removes it when the body is empty.
// The window crops and scales the picture first, since WhatsApp only takes square JPEGs.
func (a *App) apiGroupPhoto(w http.ResponseWriter, r *http.Request) {
	jid, err := groupJID(r.URL.Query().Get("chat"))
	if err != nil {
		fail(w, 400, err)
		return
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, 5<<20))
	if err != nil {
		fail(w, 400, err)
		return
	}
	if len(data) == 0 {
		data = nil
	} else if cfg, format, err := image.DecodeConfig(bytes.NewReader(data)); err != nil || format != "jpeg" || cfg.Width != cfg.Height {
		fail(w, 400, errors.New("the picture must be a square JPEG"))
		return
	}
	if _, err := a.cli.SetGroupPhoto(a.ctx, jid, data); err != nil {
		groupEditErr(w, err)
		return
	}
	img, none := a.avatarPaths(jid)
	if data == nil {
		os.Remove(img)
		os.WriteFile(none, nil, 0o644)
	} else {
		os.MkdirAll(filepath.Dir(img), 0o755)
		os.WriteFile(img, data, 0o644)
		os.Remove(none)
	}
	a.hub.Send(map[string]any{"t": "avatar", "jid": jid.String()})
	writeJSON(w, map[string]bool{"ok": true})
}

func (a *App) apiLeave(w http.ResponseWriter, r *http.Request) {
	var req msgReq
	if err := readJSON(r, &req); err != nil {
		fail(w, 400, err)
		return
	}
	jid, err := types.ParseJID(req.Chat)
	if err != nil || jid.Server != types.GroupServer {
		fail(w, 400, errors.New("not a group"))
		return
	}
	if err := a.cli.LeaveGroup(a.ctx, jid); err != nil {
		fail(w, 502, err)
		return
	}
	go a.refreshGroup(jid)
	writeJSON(w, map[string]bool{"ok": true})
}
