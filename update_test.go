package main

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// feed is a release server with one release on it, signed with its own key.
type feed struct {
	key      ed25519.PrivateKey
	note     []byte
	exe      []byte
	down     bool
	fetches  int
	noteCode int
}

func (f *feed) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case f.down:
		http.Error(w, "down", 503)
	case strings.HasSuffix(r.URL.Path, "/latest/download/update.json"):
		if f.note == nil {
			http.NotFound(w, r)
			return
		}
		w.Write(f.note)
	case strings.HasSuffix(r.URL.Path, "/whatsuplite.exe"):
		f.fetches++
		w.Write(f.exe)
	default:
		http.NotFound(w, r)
	}
}

func (f *feed) release(v, exe string) updateNote {
	h := sha256.Sum256([]byte(exe))
	n := updateNote{Version: v, SHA256: hex.EncodeToString(h[:]), Size: int64(len(exe))}
	n.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(f.key, n.signed()))
	f.exe = []byte(exe)
	f.note, _ = json.Marshal(n)
	return n
}

// setup gives an app at version 1.0.0 in a folder of its own, looking at a feed.
func setup(t *testing.T) (*updater, *feed) {
	t.Helper()
	pub, key, _ := ed25519.GenerateKey(nil)
	spare, _, _ := ed25519.GenerateKey(nil)
	f := &feed{key: key}
	srv := httptest.NewServer(f)
	oldV, oldF, oldK := version, updateFrom, updateKeys
	version, updateFrom = "1.0.0", srv.URL
	updateKeys = base64.StdEncoding.EncodeToString(spare) + " " + base64.StdEncoding.EncodeToString(pub)
	t.Cleanup(func() { srv.Close(); version, updateFrom, updateKeys = oldV, oldF, oldK })
	home := t.TempDir()
	u := newUpdater(filepath.Join(home, "data"))
	os.MkdirAll(u.data, 0o755)
	u.exe = filepath.Join(home, "app", "whatsuplite.exe")
	os.MkdirAll(filepath.Dir(u.exe), 0o755)
	os.WriteFile(u.exe, []byte("exe 1.0.0"), 0o755)
	u.try = func(string, string) error { return nil }
	return u, f
}

func is(t *testing.T, path, want string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if want == "" {
		if err == nil {
			t.Fatalf("%s should be gone, holds %q", path, b)
		}
	} else if string(b) != want {
		t.Fatalf("%s holds %q (%v), want %q", path, b, err, want)
	}
}

func left(u *updater) (names []string) {
	files, _ := os.ReadDir(u.dir)
	for _, f := range files {
		names = append(names, f.Name())
	}
	return names
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestNewer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"1.0.1", "1.0.0", true}, {"1.0.10", "1.0.9", true}, {"0.3.0", "0.2.99", true}, {"1.0.0", "1.0.0", false}, {"0.9.9", "1.0.0", false},
		{"v1.0.1", "1.0.0", false}, {"1.0.1-beta", "1.0.0", false}, {"1.0", "0.9.0", false}, {"", "1.0.0", false}, {"1.0.1", "", false}, {"999999.0.0", "1.0.0", false}} {
		if newer(c.a, c.b) != c.want {
			t.Errorf("newer(%q, %q) = %v", c.a, c.b, !c.want)
		}
	}
}

func TestNoteNeedsASignature(t *testing.T) {
	u, f := setup(t)
	good := f.release("1.1.0", "exe 1.1.0")
	if _, err := readNote(f.note); err != nil {
		t.Fatal(err)
	}
	_, stranger, _ := ed25519.GenerateKey(nil)
	for name, spoil := range map[string]func(*updateNote){
		"version":      func(n *updateNote) { n.Version = "1.2.0" },
		"hash":         func(n *updateNote) { n.SHA256 = strings.Repeat("0", 64) },
		"size":         func(n *updateNote) { n.Size++ },
		"no signature": func(n *updateNote) { n.Sig = "" },
		"stranger":     func(n *updateNote) { n.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(stranger, n.signed())) },
		"path in version": func(n *updateNote) {
			n.Version = "../../x"
			n.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(f.key, n.signed()))
		},
		"huge": func(n *updateNote) {
			n.Size = maxExe + 1
			n.Sig = base64.StdEncoding.EncodeToString(ed25519.Sign(f.key, n.signed()))
		},
	} {
		n := good
		spoil(&n)
		f.note, _ = json.Marshal(n)
		if err := u.check(); err == nil {
			t.Errorf("%s: accepted", name)
		}
		is(t, u.exe, "exe 1.0.0")
	}
	for _, junk := range []string{"", "{}", "[]", "<html>", `{"version":1}`} {
		f.note = []byte(junk)
		if err := u.check(); err == nil {
			t.Errorf("%q: accepted", junk)
		}
	}
	if f.fetches != 0 {
		t.Errorf("fetched %d exes on bad notes", f.fetches)
	}
}

func TestUpdate(t *testing.T) {
	u, f := setup(t)
	said := ""
	u.tell(func(v string, byHand bool) { said = v })
	f.release("1.1.0", "exe 1.1.0")
	must(t, u.check())
	is(t, u.exe, "exe 1.1.0")
	st := u.readState()
	if st == nil || st.To != "1.1.0" || said != "1.1.0" {
		t.Fatalf("state %+v, said %q", st, said)
	}
	is(t, st.Old, "exe 1.0.0")
	must(t, u.check()) // the same release again
	if f.fetches != 1 {
		t.Fatalf("fetched %d times", f.fetches)
	}
	version = "1.1.0" // the next start
	if back, failing := u.starting(); back != "" || failing {
		t.Fatal("went back at once")
	}
	u.proved()
	if u.readState() != nil || len(left(u)) != 0 {
		t.Fatalf("left behind: %v", left(u))
	}
	is(t, u.exe, "exe 1.1.0")
	is(t, u.exe+".new", "")
}

func TestOldReleasesAreLeft(t *testing.T) {
	u, f := setup(t)
	for _, v := range []string{"1.0.0", "0.9.0"} {
		f.release(v, "exe "+v)
		must(t, u.check())
	}
	f.note = nil // a release without a note, like the ones before 0.2.2
	must(t, u.check())
	if f.fetches != 0 || u.readState() != nil {
		t.Fatal("took an old release")
	}
	is(t, u.exe, "exe 1.0.0")
}

func TestWrongFile(t *testing.T) {
	u, f := setup(t)
	for _, exe := range []string{"exe 6.6.6", "exe", "", "exe 1.1.0 and more"} {
		f.release("1.1.0", "exe 1.1.0")
		f.exe = []byte(exe)
		if u.check() == nil {
			t.Errorf("took %q", exe)
		}
		is(t, u.exe, "exe 1.0.0")
		if len(left(u)) != 0 || u.last.IsZero() { // and it isn't fetched again every hour
			t.Errorf("%q left %v, last look %v", exe, left(u), u.last)
		}
	}
}

func TestExeThatWindowsRefuses(t *testing.T) {
	u, f := setup(t)
	u.try = func(string, string) error { return errors.New("blocked by policy") }
	f.release("1.1.0", "exe 1.1.0")
	for range 2 {
		if u.check() == nil {
			t.Fatal("no error")
		}
		is(t, u.exe, "exe 1.0.0")
	}
	if v, _ := u.status(); f.fetches != 1 || v != "" || u.last.IsZero() {
		t.Fatalf("fetched %d times, offers %q", f.fetches, v)
	}
	u.try = func(string, string) error { return nil }
	must(t, u.check())
	is(t, u.exe, "exe 1.1.0")
}

func TestTryExe(t *testing.T) {
	junk := filepath.Join(t.TempDir(), "whatsuplite.exe")
	os.WriteFile(junk, []byte("not a program"), 0o755)
	if tryExe(junk, "1.0.0") == nil {
		t.Error("a text file passed as a program")
	}
	if tryExe(filepath.Join(os.Getenv("SystemRoot"), "System32", "whoami.exe"), "1.0.0") == nil {
		t.Error("another program passed as WhatsUpLite")
	}
}

func TestOffline(t *testing.T) {
	u, f := setup(t)
	f.down = true
	if u.check() == nil || !u.last.IsZero() {
		t.Fatal("a failed look counts as a look")
	}
	f.down = false
	f.release("1.1.0", "exe 1.1.0")
	must(t, u.check())
	is(t, u.exe, "exe 1.1.0")
}

func TestWayBack(t *testing.T) {
	u, f := setup(t)
	f.release("1.1.0", "exe 1.1.0")
	must(t, u.check())
	version = "1.1.0"
	for i := range maxStarts {
		if back, failing := u.starting(); back != "" || failing {
			t.Fatalf("went back at start %d", i+1)
		}
	}
	if back, _ := u.starting(); back != u.exe {
		t.Fatal("didn't go back")
	}
	is(t, u.exe, "exe 1.0.0")

	version = "1.0.0" // the old one is running again
	u = &updater{exe: u.exe, dir: u.dir, data: u.data, try: u.try}
	if back, failing := u.starting(); back != "" || failing || len(left(u)) != 0 {
		t.Fatalf("left behind: %v", left(u))
	}
	if files, _ := os.ReadDir(filepath.Dir(u.exe)); len(files) != 1 {
		t.Fatalf("left beside the app: %v", files)
	}
	must(t, u.check())
	is(t, u.exe, "exe 1.0.0") // not the bad one again
	f.release("1.1.1", "exe 1.1.1")
	must(t, u.check())
	is(t, u.exe, "exe 1.1.1")
}

func TestTwoUpdatesBeforeARestart(t *testing.T) {
	u, f := setup(t)
	f.release("1.1.0", "exe 1.1.0")
	must(t, u.check())
	f.release("1.2.0", "exe 1.2.0")
	must(t, u.check())
	is(t, u.exe, "exe 1.2.0")
	st := u.readState()
	if st.To != "1.2.0" {
		t.Fatal(st)
	}
	is(t, st.Old, "exe 1.0.0") // the way back is to what ran, not to what never did
	version = "1.2.0"
	u.starting()
	u.proved()
	if len(left(u)) != 0 {
		t.Fatalf("left behind: %v", left(u))
	}
}

func TestFolderThatCantBeWritten(t *testing.T) {
	u, f := setup(t)
	os.MkdirAll(filepath.Join(u.exe+".new", "in the way"), 0o755)
	f.release("1.1.0", "exe 1.1.0")
	must(t, u.check())
	if v, byHand := u.status(); v != "1.1.0" || !byHand {
		t.Fatal(v, byHand)
	}
	is(t, u.exe, "exe 1.0.0")
	if u.readState() != nil {
		t.Fatal("state without a swap")
	}
}

func TestCleaningUpLeavesOtherCopies(t *testing.T) {
	u, _ := setup(t)
	for _, n := range []string{"whatsuplite.old-20261207.exe", "whatsuplite.prev.exe", "whatsuplite (1).exe", "notes.txt"} {
		os.WriteFile(filepath.Join(filepath.Dir(u.exe), n), []byte("mine"), 0o644)
	}
	gone := u.exe + besideMark + "x.exe"
	os.WriteFile(gone, []byte("old"), 0o644)
	u.starting()
	is(t, gone, "")
	files, _ := os.ReadDir(filepath.Dir(u.exe))
	if len(files) != 5 {
		t.Fatalf("%v", files)
	}
}

func TestExeReplacedByHand(t *testing.T) {
	u, f := setup(t)
	f.release("1.1.0", "exe 1.1.0")
	must(t, u.check())
	version = "3.0.0"
	if back, _ := u.starting(); back != "" || u.readState() != nil || len(left(u)) != 0 {
		t.Fatal("the swap is still remembered")
	}
}

// A version that has been fine for weeks can start to fail, from a message it can't handle or a damaged file. There is no
// old exe any more, so an update is the only way out, and it has to come before whatever fails.
func TestRescue(t *testing.T) {
	u, f := setup(t)
	for i := range maxStarts {
		if _, failing := u.starting(); failing {
			t.Fatalf("failing at start %d", i+1)
		}
	}
	if back, failing := u.starting(); back != "" || !failing {
		t.Fatal(back, failing)
	}
	if u.rescue(5 * time.Second) {
		t.Fatal("rescued by nothing")
	}
	f.release("1.0.1", "exe 1.0.1")
	if !u.rescue(5 * time.Second) {
		t.Fatal("not rescued")
	}
	is(t, u.exe, "exe 1.0.1")
	u.setEnabled(false)
	if u.rescue(time.Second) {
		t.Fatal("asked although it is switched off")
	}
}

func TestShutdownsDontCount(t *testing.T) {
	u, f := setup(t)
	f.release("1.1.0", "exe 1.1.0")
	must(t, u.check())
	version = "1.1.0"
	for range 5 { // Windows restarts again and again before the window is up
		if back, failing := u.starting(); back != "" || failing {
			t.Fatal("a shutdown counted as a failure")
		}
		u.leaving(true)
	}
	if u.readState() == nil {
		t.Fatal("proved without a window")
	}
	u.starting()
	u.pageUp.Store(true)
	u.leaving(false)
	if u.readState() != nil || len(left(u)) != 0 {
		t.Fatal("not proved after a good run")
	}
	u.pageUp.Store(false)
	u.starting() // a crash, then a shutdown: the crash still counts
	u.starting()
	u.leaving(true)
	if n := u.readCount().N; n != 1 {
		t.Fatalf("%d failures", n)
	}
	u.starting() // an empty window, and the user quits after a while
	u.began = time.Now().Add(-time.Minute)
	u.leaving(false)
	if n := u.readCount().N; n != 2 {
		t.Fatalf("%d failures", n)
	}
}

// The app is closing while a download finishes: the exe has to stay where it is.
func TestNoSwapWhileClosing(t *testing.T) {
	u, f := setup(t)
	f.release("1.1.0", "exe 1.1.0")
	u.leaving(false)
	if err := u.check(); !errors.Is(err, errEnding) {
		t.Fatal(err)
	}
	is(t, u.exe, "exe 1.0.0")
	if v, byHand := u.status(); v != "" || byHand || u.readState() != nil {
		t.Fatal(v, byHand)
	}
}

func TestNewExeTakenAway(t *testing.T) {
	u, f := setup(t)
	f.release("1.1.0", "exe 1.1.0")
	must(t, u.check())
	u.repair()
	is(t, u.exe, "exe 1.1.0")
	old := u.readState().Old
	os.Remove(u.exe) // a virus scanner, minutes later
	os.Rename(old, old+".held")
	u.repair() // can't yet, and must not forget
	if u.readState() == nil {
		t.Fatal("gave up")
	}
	os.Rename(old+".held", old)
	u.repair()
	is(t, u.exe, "exe 1.0.0")
	if v, _ := u.status(); v != "" || u.readState() != nil {
		t.Fatalf("still offers %q", v)
	}
	must(t, u.check())
	is(t, u.exe, "exe 1.0.0") // and it isn't put there again
}

// The way back is on the disk before anything moves.
func TestNoWayBackNoUpdate(t *testing.T) {
	u, f := setup(t)
	os.MkdirAll(filepath.Join(u.statePath(), "in the way"), 0o755)
	f.release("1.1.0", "exe 1.1.0")
	must(t, u.check())
	is(t, u.exe, "exe 1.0.0")
	if _, byHand := u.status(); !byHand {
		t.Fatal("not offered by hand")
	}
	if files, _ := os.ReadDir(filepath.Dir(u.exe)); len(files) != 1 {
		t.Fatalf("left beside the app: %v", files)
	}
}

func TestOnlyReleasesUpdate(t *testing.T) {
	was, env := release, os.Getenv("WHATSUPLITE_DATA")
	defer func() { release = was; os.Setenv("WHATSUPLITE_DATA", env) }()
	os.Unsetenv("WHATSUPLITE_DATA")
	release = ""
	if updatesItself(false) {
		t.Error("a copy built by hand")
	}
	release = "yes"
	if !updatesItself(false) || updatesItself(true) {
		t.Error("a release, or demo mode")
	}
	os.Setenv("WHATSUPLITE_DATA", "x")
	if updatesItself(false) {
		t.Error("a second data folder")
	}
}

func TestSwitch(t *testing.T) {
	u, f := setup(t)
	f.release("1.1.0", "exe 1.1.0")
	u.setEnabled(false)
	go u.loop(time.Millisecond)
	time.Sleep(200 * time.Millisecond)
	is(t, u.exe, "exe 1.0.0")
	u.setEnabled(true)
	for range 50 {
		if v, _ := u.status(); v != "" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	u.run.Lock()
	defer u.run.Unlock()
	is(t, u.exe, "exe 1.1.0")
}

// TestGitHub fetches a published release the way the app does. WUL_ONLINE=1 go test -run GitHub
func TestGitHub(t *testing.T) {
	if os.Getenv("WUL_ONLINE") == "" {
		t.Skip("needs the network")
	}
	u, _ := setup(t)
	updateFrom = githubReleases
	n := updateNote{Version: "0.2.1", Size: 20674560, SHA256: "984e33f2d5dfb341efea98a4cb1c3b4caa819797f93c9e49050a055d70df6304"}
	_, err := u.fetch(n)
	must(t, err)
	if err := get(githubReleases+"/download/v0.2.1/update.json", 1000, time.Minute, &strings.Builder{}); !errors.Is(err, errNoRelease) {
		t.Fatal(err)
	}
}
