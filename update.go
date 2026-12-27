package main

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

// The app updates itself from its GitHub releases. A release carries update.json, a note with the version, size and
// SHA-256 of the exe, signed with a key that is not on GitHub: this app can read someone's WhatsApp, so whoever gets
// into the GitHub account must not be able to hand every user a program. A file that passes is started once to see that
// Windows lets it run, takes the exe's place on disk, and is what opens the next time.
//
// A bad release can't be called back, so the app looks after itself: a new version that fails twice in a row gives way to
// the old one, and any version that keeps failing looks for an update before it does anything else.

const githubReleases = "https://github.com/leikauskas/whatsuplite/releases"

// Set at link time only; nothing at run time can change them.
var (
	version    = "0.2.2"        // a release raises it, and an update has to be higher
	release    = ""             // release.sh says yes; a copy someone builds from their own code is never replaced by ours
	updateFrom = githubReleases // where releases are; test builds bring their own server and key
	// Who may sign an update. There are two keys on two computers, so losing one doesn't end the updates.
	// These are the public halves, which can only check a signature.
	updateKeys  = "kOVLVPP2dC0Ho82TI/2se1BAZL/M890dGa+UBbfrjpg= Q9rRnXMRaaf6t7H2I835OO0uVzt7CCuhHNf4rhTCVQ8=" // gitleaks:allow
	settleAfter = "5m"                                                                                        // a start that lasts this long with its window up went well
)

const (
	maxExe      = 200 << 20
	updateEvery = 24 * time.Hour
	maxStarts   = 2 // this many failed starts in a row, and the next one does something about it
)

// updateNote is update.json.
type updateNote struct {
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
	Sig     string `json:"sig"`
}

// signed is the text the signature is over. release.sh writes the same.
func (n updateNote) signed() []byte {
	return []byte("whatsuplite update v1\n" + n.Version + "\n" + n.SHA256 + "\n" + strconv.FormatInt(n.Size, 10) + "\n")
}

var (
	versionShape = regexp.MustCompile(`^(\d{1,5})\.(\d{1,5})\.(\d{1,5})$`)
	hashShape    = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// newer is true when version a comes after version b. Anything that isn't a plain x.y.z is never newer.
func newer(a, b string) bool {
	x, y := versionShape.FindStringSubmatch(a), versionShape.FindStringSubmatch(b)
	if x == nil || y == nil {
		return false
	}
	for i := 1; i <= 3; i++ {
		p, _ := strconv.Atoi(x[i])
		q, _ := strconv.Atoi(y[i])
		if p != q {
			return p > q
		}
	}
	return false
}

// readNote accepts an update note only if one of the keys signed it.
func readNote(raw []byte) (n updateNote, err error) {
	if err := json.Unmarshal(raw, &n); err != nil {
		return n, fmt.Errorf("update note: %w", err)
	}
	if !versionShape.MatchString(n.Version) || !hashShape.MatchString(n.SHA256) || n.Size <= 0 || n.Size > maxExe {
		return n, errors.New("update note: malformed")
	}
	sig, err := base64.StdEncoding.DecodeString(n.Sig)
	if err != nil {
		return n, fmt.Errorf("update note: %w", err)
	}
	for _, k := range strings.Fields(updateKeys) {
		if pub, err := base64.StdEncoding.DecodeString(k); err == nil && len(pub) == ed25519.PublicKeySize && ed25519.Verify(pub, n.signed(), sig) {
			return n, nil
		}
	}
	return n, errors.New("update note: not signed by WhatsUpLite")
}

// updateState is what the next start needs to know about a swap. It is gone once the new version has proved itself.
type updateState struct {
	To  string `json:"to"`
	Old string `json:"old"` // where the exe it replaced is kept
}

// startCount is how many starts of a version have not gone well yet.
type startCount struct {
	Version string `json:"version"`
	N       int    `json:"n"`
}

type updater struct {
	exe  string // the path the app is started from; a swap leaves it the same
	dir  string // downloads and the replaced exe
	data string
	try  func(exe, version string) error

	began  time.Time
	pageUp atomic.Bool // the window has loaded its page
	wake   chan struct{}

	run   sync.Mutex // one check at a time
	disk  sync.Mutex // held while the exe is being moved: the app must not end halfway
	ended bool       // under disk: the app is closing, so no swap may start any more

	mu     sync.Mutex
	ready  string      // the version that opens next
	byHand *updateNote // or one that is here and checked, but this folder can't be written to
	last   time.Time
	say    func(ready string, byHand bool)
}

func newUpdater(dataDir string) *updater {
	exe, _ := os.Executable()
	return &updater{exe: exe, dir: filepath.Join(dataDir, "update"), data: dataDir, try: tryExe, began: time.Now(), wake: make(chan struct{}, 1)}
}

// updatesItself is false for copies built by hand, in demo mode, and for a second copy with its own data folder: that one
// shares the exe with the first, which does the updating.
func updatesItself(demo bool) bool {
	return release != "" && (updateFrom != githubReleases || !demo && os.Getenv("WHATSUPLITE_DATA") == "")
}

func settleTime() time.Duration {
	d, _ := time.ParseDuration(settleAfter)
	return d
}

func (u *updater) statePath() string { return filepath.Join(u.data, "update.json") }
func (u *updater) countPath() string { return filepath.Join(u.data, "update-starts.json") }
func (u *updater) skipPath() string  { return filepath.Join(u.data, "update-skip") }
func (u *updater) offPath() string   { return filepath.Join(u.data, "updates-off") }

func (u *updater) enabled() bool {
	_, err := os.Stat(u.offPath())
	return err != nil
}

func (u *updater) setEnabled(on bool) {
	if !on {
		os.WriteFile(u.offPath(), nil, 0o644)
		return
	}
	os.Remove(u.offPath())
	u.mu.Lock()
	u.last = time.Time{}
	u.mu.Unlock()
	select {
	case u.wake <- struct{}{}:
	default:
	}
}

// status is the version waiting for a restart, or one the user has to put in place by hand.
func (u *updater) status() (v string, byHand bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.byHand != nil {
		return u.byHand.Version, true
	}
	return u.ready, false
}

// loop looks for a new version shortly after the start and then once a day.
func (u *updater) loop(first time.Duration) {
	timer := time.NewTimer(first)
	for {
		select {
		case <-timer.C:
		case <-u.wake:
		}
		u.mu.Lock()
		due := time.Since(u.last.Round(0)) >= updateEvery // the wall clock: a sleeping laptop stops the other one
		u.mu.Unlock()
		u.repair()
		if due && u.enabled() {
			if err := u.check(); err != nil {
				logf("update: %v", err)
			}
		}
		timer.Reset(time.Hour)
	}
}

var (
	errNoRelease = errors.New("no update note in the latest release")
	errWrongFile = errors.New("the file is not the one that was signed")
	errEnding    = errors.New("the app is closing")
)

type watched struct {
	io.Reader
	alive *time.Timer
	stall time.Duration
}

func (w watched) Read(b []byte) (int, error) {
	w.alive.Reset(w.stall)
	return w.Reader.Read(b)
}

// get fetches at most max bytes. It gives up when nothing arrives for as long as stall; there is no limit on the whole,
// so a slow line gets there too.
func get(url string, max int64, stall time.Duration, to io.Writer) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	alive := time.AfterFunc(stall, cancel)
	defer alive.Stop()
	r, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return err
	}
	r.Header.Set("User-Agent", appID)
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return errNoRelease
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", url, res.Status)
	}
	n, err := io.Copy(to, io.LimitReader(watched{res.Body, alive, stall}, max+1))
	if err == nil && n > max {
		return errWrongFile
	}
	return err
}

// check fetches the newest version, if there is one, and puts it in place. An error leaves the running app as it was.
func (u *updater) check() error {
	u.run.Lock()
	defer u.run.Unlock()
	var raw strings.Builder
	err := get(updateFrom+"/latest/download/update.json", 64<<10, 15*time.Second, &raw)
	if err != nil && !errors.Is(err, errNoRelease) {
		return err // offline, most likely: the next look is in an hour
	}
	u.mu.Lock()
	u.last = time.Now()
	have := version
	if u.ready != "" {
		have = u.ready
	}
	u.mu.Unlock()
	if err != nil {
		return nil
	}
	n, err := readNote([]byte(raw.String()))
	if err != nil {
		return err
	}
	if skip, _ := os.ReadFile(u.skipPath()); !newer(n.Version, have) || strings.TrimSpace(string(skip)) == n.Version {
		return nil
	}
	file, err := u.fetch(n)
	if err != nil {
		if !errors.Is(err, errWrongFile) { // the line dropped: again in an hour. A wrong file waits for tomorrow
			u.mu.Lock()
			u.last = time.Time{}
			u.mu.Unlock()
		}
		return err
	}
	if err := u.try(file, n.Version); err != nil {
		return fmt.Errorf("%s doesn't start on this computer: %w", n.Version, err)
	}
	if err := u.swap(file, n); errors.Is(err, errEnding) {
		return err
	} else if err != nil {
		logf("update: %s can't be put in place: %v", n.Version, err)
		u.announce("", &n)
		return nil
	}
	logf("update: %s is in place and opens next time", n.Version)
	u.announce(n.Version, nil)
	return nil
}

func (u *updater) announce(ready string, byHand *updateNote) {
	u.mu.Lock()
	u.ready, u.byHand = ready, byHand
	say := u.say
	u.mu.Unlock()
	if say != nil {
		say(u.status())
	}
}

// tell sets who hears about a change of status.
func (u *updater) tell(say func(ready string, byHand bool)) {
	u.mu.Lock()
	u.say = say
	u.mu.Unlock()
}

func (u *updater) fileFor(n updateNote) string {
	return filepath.Join(u.dir, "whatsuplite-"+n.Version+".exe")
}

// fetch downloads the exe a note describes, unless it is already here from an earlier try.
func (u *updater) fetch(n updateNote) (string, error) {
	if err := os.MkdirAll(u.dir, 0o755); err != nil {
		return "", err
	}
	path := u.fileFor(n)
	if matches(path, n) == nil {
		return path, nil
	}
	f, err := os.Create(path + ".part")
	if err != nil {
		return "", err
	}
	err = get(updateFrom+"/download/v"+n.Version+"/whatsuplite.exe", n.Size, time.Minute, f)
	if e := f.Close(); err == nil {
		err = e
	}
	if err == nil {
		err = matches(path+".part", n)
	}
	if err == nil {
		err = rename(path+".part", path)
	}
	if err != nil {
		os.Remove(path + ".part")
		return "", fmt.Errorf("download %s: %w", n.Version, err)
	}
	return path, nil
}

// matches checks a file against the size and hash in a note.
func matches(path string, n updateNote) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	size, err := io.Copy(h, f)
	if err != nil {
		return err
	}
	if size != n.Size || hex.EncodeToString(h.Sum(nil)) != n.SHA256 {
		return errWrongFile
	}
	return nil
}

func versionLine(v string) string { return appID + " " + v }

// tryExe starts a downloaded exe just to hear its version. Smart App Control and virus scanners can refuse a program they
// haven't seen before, and then the user must keep the one that works.
func tryExe(path, want string) error {
	cmd := exec.Command(path, "--version")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	var out strings.Builder
	cmd.Stdout = &out
	if err := cmd.Start(); err != nil {
		return err
	}
	timer := time.AfterFunc(time.Minute, func() { cmd.Process.Kill() })
	defer timer.Stop()
	if err := cmd.Wait(); err != nil {
		return err
	}
	if got := strings.TrimSpace(out.String()); got != versionLine(want) {
		return fmt.Errorf("it says it is %q", got)
	}
	return nil
}

// swap puts a checked file where the app is started from. Windows lets a running exe be renamed but not overwritten, so
// the old one moves aside and keeps running until the app is closed. Everything that can fail or take time happens while
// the old exe is still in its place; what is left are two renames.
func (u *updater) swap(file string, n updateNote) error {
	u.disk.Lock()
	defer u.disk.Unlock()
	if u.ended {
		return errEnding
	}
	if matches(u.exe, n) == nil { // another copy of the app has done it already
		return nil
	}
	next := u.exe + ".new" // beside the exe, so putting it there later is a rename and not a copy
	defer func() { os.Remove(next) }()
	if err := copyFile(file, next); err != nil {
		return err
	}
	if err := matches(next, n); err != nil {
		return err
	}
	// Moving the new file once waits out a virus scanner that is still reading it, and shows whether the data folder is on
	// the same drive. If it isn't, the old exe stays beside the new one.
	os.MkdirAll(u.dir, 0o755)
	id := strconv.FormatInt(time.Now().UnixNano(), 36) + ".exe"
	old, moved := filepath.Join(u.dir, "old-"+id), filepath.Join(u.dir, "next-"+id)
	if os.Rename(next, moved) != nil {
		old, moved = u.exe+besideMark+id, u.exe+besideMark+"next-"+id
		if err := rename(next, moved); err != nil {
			return err
		}
	}
	next = moved

	before := u.readState()
	st := &updateState{To: n.Version, Old: old}
	if before != nil && before.To != version {
		st.Old = before.Old // a second update before a restart: go back to what runs now, not to what never ran
	}
	if err := u.writeState(st); err != nil { // no way back, no update
		return err
	}
	err := rename(u.exe, old)
	if err == nil {
		if err = rename(next, u.exe); err == nil {
			os.Remove(file)
			return nil
		}
		if e := rename(old, u.exe); e != nil {
			logf("update: the old exe is at %s and can't go back: %v", old, e)
		}
	}
	if before != nil {
		u.writeState(before)
	} else {
		os.Remove(u.statePath())
	}
	return err
}

// repair puts the running exe back when the new one has vanished: a virus scanner can take a file away minutes later, and
// then the app would not start any more.
func (u *updater) repair() {
	u.disk.Lock()
	defer u.disk.Unlock()
	u.mu.Lock()
	ready := u.ready
	u.mu.Unlock()
	if ready == "" {
		return
	}
	if _, err := os.Stat(u.exe); !errors.Is(err, os.ErrNotExist) {
		return
	}
	st := u.readState()
	if st == nil {
		return
	}
	err := rename(st.Old, u.exe)
	logf("update: %s has been taken away, putting %s back: %v", ready, version, err)
	if err != nil {
		return // again in an hour, and when the app closes
	}
	os.WriteFile(u.skipPath(), []byte(ready), 0o644)
	os.Remove(u.statePath())
	u.announce("", nil)
}

// rename tries for a few seconds: a virus scanner may hold a new file for a moment.
func rename(from, to string) (err error) {
	for range 10 {
		if err = os.Rename(from, to); err == nil || errors.Is(err, os.ErrNotExist) {
			return err
		}
		time.Sleep(300 * time.Millisecond)
	}
	return err
}

// Replaced exes are named so that cleaning up can't touch a copy the user keeps beside the app.
const besideMark = ".replaced-by-update-"

func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(to)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if e := out.Sync(); err == nil {
		err = e
	}
	if e := out.Close(); err == nil {
		err = e
	}
	return err
}

func (u *updater) readState() *updateState {
	b, err := os.ReadFile(u.statePath())
	if err != nil {
		return nil
	}
	st := &updateState{}
	if json.Unmarshal(b, st) != nil || st.To == "" {
		return nil
	}
	return st
}

func (u *updater) writeState(st *updateState) error { return writeSynced(u.statePath(), st) }

// writeSynced returns when the file is on the disk, so a power cut right after can't lose it.
func writeSynced(path string, v any) error {
	b, _ := json.Marshal(v)
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if e := f.Sync(); err == nil {
		err = e
	}
	if e := f.Close(); err == nil {
		err = e
	}
	return err
}

func (u *updater) readCount() (c startCount) {
	b, _ := os.ReadFile(u.countPath())
	if json.Unmarshal(b, &c) != nil || c.Version != version {
		return startCount{Version: version}
	}
	return c
}

// starting runs first in every start. After too many failed starts in a row it puts the old exe back, if this version
// came by an update that hasn't proved itself, and returns its path to be started in place of this one. Without an old
// exe to go back to, failing is true and the app should look for an update before anything else.
func (u *updater) starting() (goBack string, failing bool) {
	c := u.readCount()
	failing = c.N >= maxStarts
	c.N++
	writeSynced(u.countPath(), c)
	st := u.readState()
	if st == nil || st.To != version { // or someone put another exe here by hand, or this is the old one again
		os.Remove(u.statePath())
		u.cleanUp()
		return "", failing
	}
	if !failing {
		return "", false
	}
	if _, err := os.Stat(st.Old); err != nil {
		return "", true
	}
	logf("update: %s failed %d times, going back", version, c.N-1)
	bad := u.exe + besideMark + strconv.FormatInt(time.Now().UnixNano(), 36) + ".exe"
	if err := rename(u.exe, bad); err != nil {
		logf("update: %v", err)
		return "", true
	}
	if err := rename(st.Old, u.exe); err != nil {
		logf("update: %v", err)
		rename(bad, u.exe)
		return "", true
	}
	os.WriteFile(u.skipPath(), []byte(version), 0o644) // wait for the version after this one
	os.Remove(u.statePath())
	return u.exe, false
}

// rescue is for a version that keeps failing: it takes whatever update there is and returns true if one is in place.
// It gives up after a while, since the failures may have nothing to do with the version.
func (u *updater) rescue(patience time.Duration) bool {
	if !u.enabled() {
		return false
	}
	logf("update: %s keeps failing, looking for a newer version first", version)
	done := make(chan error, 1)
	go func() { done <- u.check() }() // seconds when there is nothing new or no network; as long as the download takes otherwise
	select {
	case err := <-done:
		if err != nil {
			logf("update: %v", err)
		}
	case <-time.After(patience):
	}
	v, byHand := u.status()
	if byHand { // the button that offers this may never be seen
		u.showFile()
	}
	return v != "" && !byHand
}

// watch ends an unproved version that shows no window. It would hold on to its place for ever: every click only finds
// that the app is running already. The first start on a slow computer takes about a minute.
func (u *updater) watch() {
	if st := u.readState(); st == nil || st.To != version {
		return
	}
	time.AfterFunc(settleTime(), func() {
		if u.pageUp.Load() {
			return
		}
		u.disk.Lock() // not halfway through a swap to the version after it
		log.Fatalf("update: %s shows no window", version)
	})
}

// proved is called when this version has run for a while with its window up: the old exe can go.
func (u *updater) proved() {
	u.disk.Lock()
	defer u.disk.Unlock()
	os.Remove(u.countPath())
	if st := u.readState(); st != nil && st.To == version {
		logf("update: now on %s", version)
		os.Remove(u.statePath())
		u.cleanUp()
	}
}

// leaving runs before the app ends. It waits for a swap to finish and lets no other begin. A start that Windows cut short,
// or the user within half a minute, isn't held against the version. Someone who quits after looking at an empty window for
// longer is telling us something, and that start counts as failed.
func (u *updater) leaving(shutdown bool) {
	u.repair()
	u.disk.Lock()
	u.ended = true
	u.disk.Unlock()
	if u.pageUp.Load() {
		u.proved()
		return
	}
	if !shutdown && time.Since(u.began) > 30*time.Second {
		return
	}
	u.disk.Lock()
	defer u.disk.Unlock()
	if c := u.readCount(); c.N > 1 {
		c.N--
		writeSynced(u.countPath(), c)
	} else {
		os.Remove(u.countPath())
	}
}

// cleanUp removes replaced exes. One can still be in use, as the MCP server of an open Claude session; it goes next time.
func (u *updater) cleanUp() {
	files, _ := os.ReadDir(u.dir)
	for _, f := range files {
		os.Remove(filepath.Join(u.dir, f.Name()))
	}
	os.Remove(u.dir) // only when empty
	files, _ = os.ReadDir(filepath.Dir(u.exe))
	for _, f := range files {
		if strings.HasPrefix(f.Name(), filepath.Base(u.exe)+besideMark) {
			os.Remove(filepath.Join(filepath.Dir(u.exe), f.Name()))
		}
	}
}

// startAgain opens the exe that is now in place. It waits for this process to end, because only one may run.
func startAgain(exe string, args ...string) error {
	if len(args) > 1 && args[0] == "--after" { // meant for this process
		args = args[2:]
	}
	cmd := exec.Command(exe, append([]string{"--after", strconv.Itoa(os.Getpid())}, args...)...)
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// waitFor returns when the process with this id has ended, or after half a minute.
func waitFor(pid string) {
	id, err := strconv.ParseUint(pid, 10, 32)
	if err != nil {
		return
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(id))
	if err != nil {
		return
	}
	windows.WaitForSingleObject(h, 30_000)
	windows.CloseHandle(h)
}

// apiRestart opens the new version now. The page hands over its half-written messages, which live in the page only.
func (a *App) apiRestart(w http.ResponseWriter, r *http.Request) {
	if v, byHand := a.updates.status(); v == "" || byHand {
		fail(w, 409, errors.New("there is no update to open"))
		return
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil || !json.Valid(b) {
		fail(w, 400, errors.New("drafts must be JSON"))
		return
	}
	switch { // what would be lost without a word
	case a.props.waiting():
		fail(w, 409, errors.New("answer the waiting draft first"))
		return
	case a.claude.working():
		fail(w, 409, errors.New("Claude is still answering"))
		return
	case a.sending.Load() > 1: // this request is one of them
		fail(w, 409, errors.New("still sending"))
		return
	}
	if err := os.WriteFile(a.draftsPath(), b, 0o600); err != nil {
		fail(w, 500, err)
		return
	}
	var args []string
	if a.demo {
		args = append(args, "--demo")
	}
	a.updates.disk.Lock() // not in the middle of a swap
	err = startAgain(a.updates.exe, args...)
	a.updates.disk.Unlock()
	if err != nil {
		os.Remove(a.draftsPath()) // or they would come back at some later start, after they were sent
		fail(w, 500, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
	a.quit()
}

// apiUpdateFile shows a downloaded and checked version in Explorer, for a folder the app can't write to.
func (a *App) apiUpdateFile(w http.ResponseWriter, r *http.Request) {
	if err := a.updates.showFile(); err != nil {
		fail(w, 409, err)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (u *updater) showFile() error {
	u.mu.Lock()
	n := u.byHand
	u.mu.Unlock()
	if n == nil {
		return errors.New("there is no update to show")
	}
	if err := matches(u.fileFor(*n), *n); err != nil {
		return err
	}
	return exec.Command("explorer.exe", "/select,", u.fileFor(*n)).Start()
}

func (a *App) draftsPath() string { return filepath.Join(a.dataDir, "drafts.json") }

// apiDrafts returns the messages that were half written when the app restarted, once.
func (a *App) apiDrafts(w http.ResponseWriter, r *http.Request) {
	b, err := os.ReadFile(a.draftsPath())
	os.Remove(a.draftsPath())
	if err != nil || !json.Valid(b) {
		b = []byte("{}")
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(b)
}
