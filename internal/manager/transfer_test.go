package manager

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"cubeherd/internal/api"
	"cubeherd/internal/docker"
	"cubeherd/internal/host"
	"cubeherd/internal/server"
)

const (
	testMove  = "0123456789abcdef"
	otherMove = "fedcba9876543210"
)

const (
	ownLabel    = `{"Id":"c1","Config":{"Labels":{"cubeherd.id":"OWNER"}},` // OWNER becomes the id that is asked for
	upJSON      = ownLabel + `"State":{"Status":"running","Running":true,"StartedAt":"2026-01-01T00:00:00Z"},"HostConfig":{"RestartPolicy":{"Name":"unless-stopped"}}}`
	createdJSON = ownLabel + `"State":{"Status":"created","StartedAt":"0001-01-01T00:00:00Z"}}`
)

func exitedJSON(code int) string {
	return ownLabel + fmt.Sprintf(`"State":{"Status":"exited","ExitCode":%d,"StartedAt":"2026-01-01T00:00:00Z"},"HostConfig":{"RestartPolicy":{"Name":"unless-stopped"}}}`, code)
}

var policyName = regexp.MustCompile(`"RestartPolicy":\{"Name":"[a-z-]*"\}`)

// fakeEngine stands in for Docker: one container per id, kept in a file so that the fake docker command can change
// it too. "compose up" turns it into up, "compose down" and "rm" remove it, a stop turns it into stopped.
type fakeEngine struct {
	t   *testing.T
	dir string

	mu      sync.Mutex
	stopped string // state after a stop
	flush   string // answer of rcon-cli; "" = it fails
	byRCON  string // state after "stop" over RCON; "" = the command fails
	deaf    int    // rcon-cli calls that fail before that
	cmd     string // command of the last exec
	list    string // running containers
	info    string
	badNet  bool // removing a network fails
	badPol  bool // changing the restart policy fails
	badRm   bool // removing a container fails
	image   bool // the image exists locally
	down    bool // every request fails
	calls   []string
	onStop  func()
}

func (f *fakeEngine) set(name, content string) {
	f.t.Helper()
	p := filepath.Join(f.dir, name)
	if content == "" {
		os.Remove(p)
		return
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// used returns the changing requests and the docker commands so far.
func (f *fakeEngine) used() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, _ := os.ReadFile(filepath.Join(f.dir, "cli"))
	return strings.Join(f.calls, "\n") + "\n" + string(b)
}

func (f *fakeEngine) with(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

func (f *fakeEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/v1.44")
	if f.down {
		http.Error(w, `{"message":"engine down"}`, http.StatusInternalServerError)
		return
	}
	if r.Method != http.MethodGet {
		f.calls = append(f.calls, r.Method+" "+path)
	}
	state := filepath.Join(f.dir, "container")
	switch {
	case path == "/info":
		io.WriteString(w, f.info)
	case path == "/containers/json":
		io.WriteString(w, f.list)
	case strings.HasPrefix(path, "/images/") && f.image:
		io.WriteString(w, "{}")
	case strings.HasPrefix(path, "/volumes/"), strings.HasPrefix(path, "/images/"):
		http.NotFound(w, r)
	case strings.HasSuffix(path, "/exec"):
		var req struct{ Cmd []string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.cmd = strings.Join(req.Cmd, " ")
		f.calls = append(f.calls, "exec "+f.cmd)
		io.WriteString(w, `{"Id":"e1"}`)
	case path == "/exec/e1/start":
		hdr := make([]byte, 8)
		hdr[0] = 1
		binary.BigEndian.PutUint32(hdr[4:], uint32(len(f.flush)))
		w.Write(hdr)
		io.WriteString(w, f.flush)
	case strings.HasPrefix(path, "/networks/"):
		if f.badNet {
			http.Error(w, `{"message":"network has active endpoints"}`, http.StatusForbidden)
		}
	case f.badPol && strings.HasSuffix(path, "/update"), f.badRm && r.Method == http.MethodDelete:
		http.Error(w, `{"message":"try again"}`, http.StatusInternalServerError)
	case strings.HasSuffix(path, "/update"):
		var req struct{ RestartPolicy struct{ Name string } }
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.calls = append(f.calls, "policy "+req.RestartPolicy.Name)
		b, err := os.ReadFile(state)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		f.set("container", policyName.ReplaceAllString(string(b), `"RestartPolicy":{"Name":"`+req.RestartPolicy.Name+`"}`))
		io.WriteString(w, `{}`)
	case path == "/exec/e1/json" && f.cmd == "rcon-cli stop":
		if f.byRCON == "" {
			io.WriteString(w, `{"ExitCode":1}`)
			return
		}
		f.set("container", f.byRCON)
		io.WriteString(w, `{"ExitCode":0}`)
	case path == "/exec/e1/json":
		code := 0
		if strings.HasPrefix(f.cmd, "rcon-cli") {
			if f.flush == "" || f.deaf > 0 {
				code = 1
			}
			f.deaf--
		}
		fmt.Fprintf(w, `{"ExitCode":%d}`, code)
	case strings.Contains(path, "."): // a helper container
		http.NotFound(w, r)
	case strings.HasSuffix(path, "/stop"):
		if f.onStop != nil {
			f.onStop()
		}
		f.set("container", f.stopped)
	case r.Method == http.MethodDelete:
		os.Remove(state)
	default:
		b, err := os.ReadFile(state)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		owner := strings.TrimSuffix(strings.TrimPrefix(path, "/containers/mc-"), "/json")
		io.WriteString(w, strings.Replace(string(b), "OWNER", owner, 1))
	}
}

// foreign is the same container without Cubeherd's label.
func foreign(state string) string { return strings.Replace(state, "OWNER", "somebody", 1) }

func transferFixture(t *testing.T) (*Manager, *server.Server, *fakeEngine) {
	t.Helper()
	m, s, _ := lockFixture(t)
	f := &fakeEngine{t: t, dir: t.TempDir(), stopped: exitedJSON(0), flush: "Saving the game (this may take a moment!)Saved the game",
		list: "[]", info: `{"NCPU":4,"MemTotal":17179869184}`}
	script := `#!/bin/sh
cd '` + f.dir + `' || exit 1
echo "cli $*" >>cli
all="$*"
while [ $# -gt 0 ]; do
  if [ "$1" = --project-directory ] && [ -f "$2/.cubeherd-move-ran" ]; then echo noted >>cli; fi
  shift
done
set -- "$all"
[ -x hook ] && ./hook
case "$*" in
*" up -d"*) [ -f upfail ] && { [ -f upstate ] && cp upstate container; exit 1; }; cp up container ;;
*" down"*) rm -f container ;;
"pull "*) [ -f pullfail ] && { echo "no such image" >&2; exit 1; } ;;
esac
exit 0
`
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	f.set("up", upJSON)
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	dc, err := docker.New()
	if err != nil {
		t.Fatal(err)
	}
	m.Docker = dc
	m.Hoster = &host.Reader{Docker: dc, DataDir: m.Store.Root()}
	oldWait, oldRetry, oldExit := writerWait, flushRetry, exitWait
	writerWait, flushRetry, exitWait = 0, 0, 0
	t.Cleanup(func() { writerWait, flushRetry, exitWait = oldWait, oldRetry, oldExit })
	return m, s, f
}

func newServer(id string) *server.Server {
	return &server.Server{ID: id, Name: "New", Kind: server.KindSoftware, Type: "PAPER", Version: "1.21.4", JavaTag: "java21",
		Port: 25570, MemoryGB: 4, CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestTransferValidatesIDs(t *testing.T) {
	m, s, f := transferFixture(t)
	ctx := context.Background()
	calls := map[string]func(id, move string) error{
		"Prepare": func(id, mv string) error { return m.TransferPrepare(ctx, newServer(id), mv) },
		"Lock": func(id, mv string) error {
			_, err := m.TransferLock(ctx, id, server.Move{ID: mv})
			return err
		},
		"Unlock": func(id, mv string) error { return m.TransferUnlock(ctx, id, mv, false) },
		"Moved":  func(id, mv string) error { return m.TransferMoved(ctx, id, mv) },
		"Export": func(id, mv string) error { return m.TransferExport(ctx, id, mv, api.PartBackups, io.Discard) },
		"Import": func(id, mv string) error {
			return m.TransferImport(ctx, id, mv, api.PartBackups, strings.NewReader(""))
		},
		"Digest": func(id, mv string) error {
			_, err := m.TransferDigest(ctx, id, mv, api.PartBackups)
			return err
		},
		"Commit": func(id, mv string) error { return m.TransferCommit(ctx, newServer(id), mv) },
		"Start":  func(id, mv string) error { _, err := m.TransferStart(ctx, id, mv); return err },
		"Finish": func(id, mv string) error { return m.TransferFinish(ctx, id, mv) },
		"Abort":  func(id, mv string) error { return m.TransferAbort(ctx, id, mv) },
		"Delete": func(id, mv string) error { return m.TransferDelete(ctx, id, mv) },
	}
	before := tree(t, m.Store.Root())
	for name, call := range calls {
		for _, id := range []string{"", ".", "..", "../x", `a\b`, "a.b", "a/b"} {
			if call(id, testMove) == nil {
				t.Errorf("%s accepts the id %q", name, id)
			}
		}
		for _, mv := range []string{"", "x", "../../../../etc", strings.ToUpper(testMove), testMove + "0", testMove + "\n"} {
			if call(s.ID, mv) == nil {
				t.Errorf("%s accepts the move %q", name, mv)
			}
		}
	}
	for _, id := range []string{"", "../x"} {
		if _, err := m.TransferSource(ctx, id); err == nil {
			t.Errorf("Source accepts %q", id)
		}
		if _, err := m.TransferCheck(ctx, api.TransferCheck{Server: newServer(id)}); err == nil {
			t.Errorf("Check accepts %q", id)
		}
	}
	if !maps.Equal(before, tree(t, m.Store.Root())) || strings.TrimSpace(f.used()) != "" {
		t.Errorf("something was changed: %s", f.used())
	}
}

func TestStagingNeverTouchesForeignFolder(t *testing.T) {
	ctx := context.Background()
	for name, setup := range map[string]func(m *Manager, dir string){
		"with definition":    func(m *Manager, dir string) { check(t, m.Store.Save(newServer("new"), m.globals())) },
		"without definition": func(m *Manager, dir string) { write(t, filepath.Join(dir, "data/world/level.dat"), "world") },
		"staged by another move": func(m *Manager, dir string) {
			write(t, filepath.Join(dir, server.MoveMarker), otherMove)
			write(t, filepath.Join(dir, "data/world/level.dat"), "world")
		},
	} {
		t.Run(name, func(t *testing.T) {
			m, _, f := transferFixture(t)
			f.set("container", createdJSON) // it belongs to the folder, not to the move
			dir := m.Store.Dir("new")
			setup(m, dir)
			before := tree(t, dir)
			if err := m.TransferPrepare(ctx, newServer("new"), testMove); err == nil {
				t.Error("prepare accepted the folder")
			}
			f.set("container", "")
			if err := m.TransferPrepare(ctx, newServer("new"), testMove); err == nil {
				t.Error("prepare accepted the folder without a container")
			}
			f.set("container", createdJSON)
			for _, mv := range []string{testMove, "aaaaaaaaaaaaaaaa"} {
				if err := m.TransferAbort(ctx, "new", mv); err != nil {
					t.Errorf("abort with nothing staged = %v", err)
				}
			}
			if err := m.TransferCommit(ctx, newServer("new"), testMove); err == nil {
				t.Error("commit accepted the folder")
			}
			for _, part := range []string{api.PartData, api.PartBackups} {
				if err := m.TransferImport(ctx, "new", testMove, part, strings.NewReader("")); err == nil {
					t.Errorf("import of %s accepted the folder", part)
				}
			}
			if _, err := m.TransferStart(ctx, "new", testMove); err == nil {
				t.Error("start accepted the folder")
			}
			if after := tree(t, dir); !maps.Equal(before, after) {
				t.Errorf("changed:\n%q\n%q", before, after)
			}
			if u := strings.TrimSpace(f.used()); u != "" {
				t.Errorf("Docker was used: %s", u)
			}
		})
	}
}

func TestStagedServerIsInvisible(t *testing.T) {
	m, s, f := transferFixture(t)
	ctx := context.Background()
	for range 2 { // repeating it is fine
		check(t, m.TransferPrepare(ctx, newServer("new"), testMove))
	}
	if !strings.Contains(f.used(), "cli pull") {
		t.Error("the image was not pulled")
	}
	list, err := m.Store.List()
	if err != nil || len(list) != 1 || list[0].ID != s.ID {
		t.Fatalf("List = %v, %v", list, err)
	}
	if !m.ServerExists("new") {
		t.Error("the id is not reserved")
	}
	check(t, m.TransferAbort(ctx, "new", testMove))
	check(t, m.TransferAbort(ctx, "new", testMove))
	if m.ServerExists("new") {
		t.Error("abort left the folder behind")
	}
}

func TestPrepareWithoutPull(t *testing.T) {
	m, _, f := transferFixture(t)
	f.set("pullfail", "x")
	err := m.TransferPrepare(context.Background(), newServer("new"), testMove)
	if err == nil || !strings.Contains(err.Error(), "no such image") {
		t.Errorf("err = %v, want the pull error", err)
	}
	f.with(func() { f.image = true })
	if err := m.TransferPrepare(context.Background(), newServer("new"), testMove); err != nil {
		t.Errorf("err = %v although the image exists", err)
	}
}

func TestBackupsPartRoundTrip(t *testing.T) {
	m, s, _ := transferFixture(t)
	ctx := context.Background()
	src := m.Store.Dir(s.ID)
	write(t, filepath.Join(src, "backups/20260202-040000_schedule.tar.zst"), strings.Repeat("abc", 5000))
	write(t, filepath.Join(src, "backups/.20260303-040000_manual.tar.zst.part"), "half")
	write(t, filepath.Join(src, "backups/notes.txt"), "mine")
	write(t, filepath.Join(src, "backup-meta.json"), `{"a":1}`)
	write(t, filepath.Join(src, "backup-health.json"), `{"b":2}`)
	mod := time.Date(2026, 2, 2, 4, 0, 0, 123456789, time.UTC)
	check(t, os.Chtimes(filepath.Join(src, "backups", lockBackup), mod, mod))
	if err := m.TransferExport(ctx, s.ID, testMove, api.PartBackups, io.Discard); err == nil {
		t.Error("export of a server that is not locked")
	}
	lockMove(t, m, s.ID, server.MoveMoving)

	var buf bytes.Buffer
	check(t, m.TransferExport(ctx, s.ID, testMove, api.PartBackups, &buf))
	check(t, m.TransferPrepare(ctx, newServer("new"), testMove))
	// Leftovers of an earlier attempt disappear.
	write(t, filepath.Join(m.Store.Dir("new"), "backups/20200101-040000_manual.tar.zst"), "old")
	write(t, filepath.Join(m.Store.Dir("new"), "backups", lockBackup), "a longer leftover than the original")
	check(t, m.TransferImport(ctx, "new", testMove, api.PartBackups, bytes.NewReader(buf.Bytes())))

	want := map[string]string{}
	for _, n := range []string{"backups/20260202-040000_schedule.tar.zst", "backups/" + lockBackup, "backup-meta.json", "backup-health.json"} {
		a, err := os.Stat(filepath.Join(src, n))
		check(t, err)
		b, err := os.Stat(filepath.Join(m.Store.Dir("new"), n))
		check(t, err)
		if !b.ModTime().Equal(a.ModTime().Truncate(time.Second)) {
			t.Errorf("%s: time %s, want %s", n, b.ModTime(), a.ModTime())
		}
		c, err := os.ReadFile(filepath.Join(src, n))
		check(t, err)
		want["/"+n] = string(c)
	}
	got := tree(t, m.Store.Dir("new"))
	maps.DeleteFunc(got, func(n, _ string) bool { return strings.HasPrefix(n, "/.cubeherd-move") })
	if !maps.Equal(want, got) {
		t.Errorf("got %d files, want %d: %v", len(got), len(want), got)
	}
	sum := sha256.Sum256(buf.Bytes())
	digest, err := m.TransferDigest(ctx, "new", testMove, api.PartBackups)
	if err != nil || digest != hex.EncodeToString(sum[:]) {
		t.Errorf("digest = %s, %v", digest, err)
	}
	write(t, filepath.Join(m.Store.Dir("new"), "backup-meta.json"), `{"a":2}`)
	if d, _ := m.TransferDigest(ctx, "new", testMove, api.PartBackups); d == digest {
		t.Error("the digest does not notice a change")
	}
}

func TestBackupsPartEmpty(t *testing.T) {
	m, s, _ := transferFixture(t)
	ctx := context.Background()
	check(t, os.RemoveAll(m.BackupDir(s)))
	lockMove(t, m, s.ID, server.MoveMoving)
	var buf bytes.Buffer
	check(t, m.TransferExport(ctx, s.ID, testMove, api.PartBackups, &buf))
	check(t, m.TransferPrepare(ctx, newServer("new"), testMove))
	check(t, m.TransferImport(ctx, "new", testMove, api.PartBackups, bytes.NewReader(buf.Bytes())))
	sum := sha256.Sum256(buf.Bytes())
	if d, err := m.TransferDigest(ctx, "new", testMove, api.PartBackups); err != nil || d != hex.EncodeToString(sum[:]) {
		t.Errorf("digest = %s, %v", d, err)
	}
}

func TestBackupsImportRejectsOtherNames(t *testing.T) {
	m, _, _ := transferFixture(t)
	ctx := context.Background()
	check(t, m.TransferPrepare(ctx, newServer("new"), testMove))
	good := "backups/" + lockBackup
	cases := map[string][]tar.Header{
		"parent":     {{Name: "../x", Typeflag: tar.TypeReg}},
		"definition": {{Name: "cubeherd.json", Typeflag: tar.TypeReg}},
		"compose":    {{Name: "compose.yml", Typeflag: tar.TypeReg}},
		"marker":     {{Name: server.MoveMarker, Typeflag: tar.TypeReg}},
		"script":     {{Name: "backups/x.sh", Typeflag: tar.TypeReg}},
		"dotted":     {{Name: "backups/../" + good, Typeflag: tar.TypeReg}},
		"absolute":   {{Name: "/" + good, Typeflag: tar.TypeReg}},
		"symlink":    {{Name: good, Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}},
		"hard link":  {{Name: good, Typeflag: tar.TypeLink, Linkname: "cubeherd.json"}},
		"folder":     {{Name: "backups/", Typeflag: tar.TypeDir}},
		"twice":      {{Name: good, Typeflag: tar.TypeReg}, {Name: good, Typeflag: tar.TypeReg}},
	}
	for name, headers := range cases {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for _, h := range headers {
			h.Mode = 0o644
			check(t, tw.WriteHeader(&h))
		}
		check(t, tw.Close())
		if err := m.TransferImport(ctx, "new", testMove, api.PartBackups, &buf); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	for n := range tree(t, m.Store.Root()+"/servers/new") {
		if !strings.HasPrefix(n, "/.cubeherd-move") && n != "/"+good {
			t.Errorf("%s was written", n)
		}
	}
	if err := m.TransferImport(ctx, "new", testMove, "other", strings.NewReader("")); err == nil {
		t.Error("an unknown part was accepted")
	}
}

func TestTransferDeleteNeedsMatchingMove(t *testing.T) {
	ctx := context.Background()
	for name, setup := range map[string]func(m *Manager, id string) string{
		"not locked": func(*Manager, string) string { return testMove },
		"still moving": func(m *Manager, id string) string {
			lockMove(t, m, id, server.MoveMoving)
			return testMove
		},
		"other move": func(m *Manager, id string) string {
			lockMove(t, m, id, server.MoveMoved)
			return otherMove
		},
	} {
		t.Run(name, func(t *testing.T) {
			m, s, f := transferFixture(t)
			move := setup(m, s.ID)
			before := tree(t, m.Store.Root())
			if err := m.TransferDelete(ctx, s.ID, move); err == nil {
				t.Error("deleted")
			}
			if !maps.Equal(before, tree(t, m.Store.Root())) || strings.TrimSpace(f.used()) != "" {
				t.Errorf("something was changed: %s", f.used())
			}
		})
	}
	m, s, f := transferFixture(t)
	f.set("container", exitedJSON(0))
	lockMove(t, m, s.ID, server.MoveMoving)
	if err := m.TransferMoved(ctx, s.ID, otherMove); err == nil {
		t.Error("another move marked the server")
	}
	for range 2 {
		check(t, m.TransferMoved(ctx, s.ID, testMove))
	}
	for range 2 {
		check(t, m.TransferDelete(ctx, s.ID, testMove))
	}
	if m.ServerExists(s.ID) || !strings.Contains(f.used(), " down") {
		t.Errorf("not deleted: %s", f.used())
	}
}

// When the data cannot be deleted, the definition with its lock stays, so the deletion can be repeated.
func TestFailedDeleteCanBeRepeated(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores permissions")
	}
	m, s, _ := transferFixture(t)
	ctx := context.Background()
	lockMove(t, m, s.ID, server.MoveMoved)
	world := filepath.Join(m.Store.Dir(s.ID), "data/world")
	check(t, os.Chmod(world, 0o555))
	t.Cleanup(func() { os.Chmod(world, 0o755) })
	if err := m.TransferDelete(ctx, s.ID, testMove); err == nil {
		t.Fatal("no error")
	}
	if d, err := m.Store.Get(s.ID); err != nil || d.Move == nil {
		t.Fatalf("the locked definition is gone: %+v, %v", d, err)
	}
	check(t, os.Chmod(world, 0o755))
	check(t, m.TransferDelete(ctx, s.ID, testMove))
	if m.ServerExists(s.ID) {
		t.Error("still there")
	}
}

func TestTransferCheckReports(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name  string
		want  string // part of the only error; "" = none
		setup func(m *Manager, f *fakeEngine, c *api.TransferCheck)
	}{
		{"fine", "", func(*Manager, *fakeEngine, *api.TransferCheck) {}},
		{"allowed address", "", func(_ *Manager, _ *fakeEngine, c *api.TransferCheck) { c.Server.BindIP = "10.0.0.1" }},
		{"port on another address", "", func(_ *Manager, f *fakeEngine, c *api.TransferCheck) {
			c.Server.BindIP = "10.0.0.1"
			f.list = `[{"Names":["/web"],"Ports":[{"IP":"10.0.0.2","PublicPort":25570,"Type":"tcp"}]}]`
		}},
		{"folder", "Ordner", func(m *Manager, _ *fakeEngine, c *api.TransferCheck) {
			check(t, os.Mkdir(m.Store.Dir(c.Server.ID), 0o755))
		}},
		{"container", "Container mc-new", func(_ *Manager, f *fakeEngine, _ *api.TransferCheck) { f.set("container", exitedJSON(0)) }},
		{"port of a server", "Port 25565", func(_ *Manager, _ *fakeEngine, c *api.TransferCheck) { c.Server.Port = 25565 }},
		{"port of a container", "Port 25570", func(_ *Manager, f *fakeEngine, _ *api.TransferCheck) {
			f.list = `[{"Names":["/web"],"Ports":[{"IP":"0.0.0.0","PublicPort":25570,"Type":"tcp"},{"IP":"::","PublicPort":25570,"Type":"tcp"}]}]`
		}},
		{"invalid port", "gültigen Port", func(_ *Manager, _ *fakeEngine, c *api.TransferCheck) { c.Server.Port = 0 }},
		{"address", "192.168.1.1", func(_ *Manager, _ *fakeEngine, c *api.TransferCheck) { c.Server.BindIP = "192.168.1.1" }},
		{"cpu", "CPU", func(_ *Manager, _ *fakeEngine, c *api.TransferCheck) { c.Server.CPUs = 4.5 }},
		{"memory", "Arbeitsspeicher", func(_ *Manager, _ *fakeEngine, c *api.TransferCheck) { c.Server.MemoryGB = 17 }},
		{"disk", "Speicherplatz", func(_ *Manager, _ *fakeEngine, c *api.TransferCheck) { c.Bytes = 1 << 60 }},
	} {
		t.Run(c.name, func(t *testing.T) {
			m, _, f := transferFixture(t)
			req := api.TransferCheck{Server: newServer("new"), Bytes: 1000, BindIPs: []string{"10.0.0.1"}}
			c.setup(m, f, &req)
			r, err := m.TransferCheck(ctx, req)
			check(t, err)
			if c.want == "" && len(r.Errors) > 0 || c.want != "" && (len(r.Errors) != 1 || !strings.Contains(r.Errors[0], c.want)) {
				t.Errorf("errors = %q, want %q", r.Errors, c.want)
			}
		})
	}
	m, _, f := transferFixture(t)
	f.with(func() { f.down = true })
	if r, err := m.TransferCheck(ctx, api.TransferCheck{Server: newServer("new")}); err == nil {
		t.Errorf("Docker is down, but the answer is %+v", r)
	}
	f.with(func() { f.down, f.info = false, `{}` })
	if r, err := m.TransferCheck(ctx, api.TransferCheck{Server: newServer("new")}); err == nil {
		t.Errorf("unknown host size, but the answer is %+v", r)
	}
}

func TestCommitStripsHostFields(t *testing.T) {
	m, _, _ := transferFixture(t)
	ctx := context.Background()
	s := newServer("new")
	s.DataDir, s.DataVol, s.Move, s.Suspended = "/elsewhere", "vol", &server.Move{ID: testMove, Phase: server.MoveMoving}, true
	check(t, m.TransferPrepare(ctx, s, testMove))
	taken := *s
	taken.Port = 25565 // taken since the check
	if err := m.TransferCommit(ctx, &taken, testMove); err == nil {
		t.Error("the taken port was accepted")
	}
	check(t, m.TransferCommit(ctx, s, testMove))
	d, err := m.Store.Get("new")
	check(t, err)
	if d.DataDir != "" || d.DataVol != "" || d.Move != nil || !d.Suspended || d.Port != 25570 || !d.CreatedAt.Equal(s.CreatedAt) {
		t.Errorf("stored %+v", d)
	}
	if s.DataVol != "vol" || s.Move == nil {
		t.Error("the caller's copy was changed")
	}
	// A repetition repairs the compose file.
	compose := filepath.Join(m.Store.Dir("new"), "compose.yml")
	check(t, os.Remove(compose))
	check(t, m.TransferCommit(ctx, s, testMove))
	if b, err := os.ReadFile(compose); err != nil || !strings.Contains(string(b), "./data:/data") {
		t.Errorf("compose.yml = %q, %v", b, err)
	}
	if err := m.TransferPrepare(ctx, s, testMove); err == nil {
		t.Error("prepare accepted a folder with a definition")
	}
	if err := m.TransferImport(ctx, "new", testMove, api.PartBackups, strings.NewReader("")); err == nil {
		t.Error("import into a committed server")
	}
	for range 2 {
		check(t, m.TransferFinish(ctx, "new", testMove))
	}
	for n := range tree(t, m.Store.Dir("new")) {
		if strings.HasPrefix(n, "/.cubeherd-move") {
			t.Errorf("%s is left", n)
		}
	}
	check(t, m.TransferAbort(ctx, "new", testMove))
	if _, err := m.Store.Get("new"); err != nil {
		t.Errorf("abort after finish removed the server: %v", err)
	}
}

func TestTransferLock(t *testing.T) {
	ctx := context.Background()
	mv := server.Move{ID: testMove, To: "n2", ToName: "Node 2"}
	for _, c := range []struct {
		name, before, after, flush string
		fails                      bool
	}{
		{"clean stop", upJSON, exitedJSON(0), "", false},
		{"killed after saving", upJSON, exitedJSON(137), "Saved the game", false},
		{"killed", upJSON, exitedJSON(137), "", true},
		{"killed by the image's runner", upJSON, exitedJSON(255), "", true},
		{"killed, save not confirmed", upJSON, exitedJSON(255), "Unknown command", true},
		{"still running", upJSON, upJSON, "Saved the game", true},
		{"stopped before", exitedJSON(137), exitedJSON(137), "", false},
		{"no container", "", "", "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			m, s, f := transferFixture(t)
			f.set("container", c.before)
			f.stopped, f.flush = c.after, c.flush
			f.onStop = func() {
				if d, err := m.Store.Get(s.ID); err != nil || d.Move == nil {
					t.Error("stopped before the lock was set")
				}
			}
			for try := range 2 { // a repetition must not turn a failure into a success
				got, err := m.TransferLock(ctx, s.ID, mv)
				// It does not know that the world was saved before the server was killed, so it plays safe.
				if (err != nil) != (c.fails || try > 0 && c.name == "killed after saving") {
					t.Fatalf("try %d: err = %v", try, err)
				}
				if err == nil && (got.Move == nil || got.Move.WasRunning != (c.before == upJSON)) {
					t.Errorf("try %d: returned %+v", try, got.Move)
				}
				d, err := m.Store.Get(s.ID)
				check(t, err)
				if d.Move == nil || d.Move.ID != testMove || d.Move.Phase != server.MoveMoving || d.Move.ToName != "Node 2" || d.Move.WasRunning != (c.before == upJSON) {
					t.Errorf("try %d: stored %+v", try, d.Move)
				}
			}
			if _, err := m.TransferLock(ctx, s.ID, server.Move{ID: otherMove}); !errors.Is(err, ErrMoving) {
				t.Errorf("another move: %v, want ErrMoving", err)
			}
		})
	}
}

// itzg's autopause suspends Java, which then neither saves nor stops: it is woken first.
func TestTransferLockWakesPausedServer(t *testing.T) {
	m, s, f := transferFixture(t)
	f.set("container", upJSON)
	f.stopped, f.deaf = exitedJSON(255), 2
	write(t, filepath.Join(m.Store.DataDir(s), ".paused"), "")
	if _, err := m.TransferLock(context.Background(), s.ID, server.Move{ID: testMove}); err != nil {
		t.Fatal(err)
	}
	last := -1
	for _, step := range []string{"exec pkill -CONT java", "exec rcon-cli save-all flush", "exec rm -f /data/.paused", "/stop"} {
		if i := strings.Index(f.used(), step); i <= last {
			t.Errorf("%q is missing or too early in:\n%s", step, f.used())
		} else {
			last = i
		}
	}
}

func TestTransferLockRefusesBusyServer(t *testing.T) {
	m, s, f := transferFixture(t)
	f.set("container", upJSON)
	ctx := context.Background()
	mv := server.Move{ID: testMove}
	unlocked := func(when string) {
		t.Helper()
		if d, err := m.Store.Get(s.ID); err != nil || d.Move != nil || strings.Contains(f.used(), "/stop") {
			t.Errorf("%s: %+v, %v, %s", when, d, err, f.used())
		}
	}
	done, err := m.beginWrite(s.ID)
	check(t, err)
	if _, err := m.TransferLock(ctx, s.ID, mv); !errors.Is(err, ErrBusy) {
		t.Errorf("during a write: %v", err)
	}
	unlocked("write")
	done()
	hold := make(chan struct{})
	check(t, m.run(s.ID, server.StatusBackingUp, func(*Op) error { <-hold; return nil }))
	if _, err := m.TransferLock(ctx, s.ID, mv); !errors.Is(err, ErrBusy) {
		t.Errorf("during an operation: %v", err)
	}
	unlocked("operation")
	// The rollback of a lock that was refused has nothing to do and need not wait.
	check(t, m.TransferUnlock(ctx, s.ID, testMove, false))
	check(t, m.TransferUnlock(ctx, s.ID, testMove, true)) // this move never locked it
	close(hold)
	waitOp(t, m, s.ID)
	if strings.Contains(f.used(), " up -d") {
		t.Error("started for a move that never locked the server")
	}
	lockMove(t, m, s.ID, server.MoveMoving)
	hold = make(chan struct{})
	check(t, m.runLocked(s.ID, server.StatusMoving, func(*Op) error { <-hold; return nil }))
	for len(m.wake) > 0 {
		<-m.wake
	}
	if err := m.TransferUnlock(ctx, s.ID, testMove, true); !errors.Is(err, ErrBusy) || len(m.wake) > 0 {
		t.Errorf("unlock of a busy server = %v, scheduler woken: %v", err, len(m.wake) > 0)
	}
	close(hold)
	waitOp(t, m, s.ID)
	_, err = m.Store.Update(s.ID, m.globals(), func(d *server.Server) { d.Move = nil })
	check(t, err)
	f.with(func() { f.down = true })
	if _, err := m.TransferLock(ctx, s.ID, server.Move{ID: otherMove}); err == nil {
		t.Error("locked without knowing the state of the container")
	}
	unlocked("Docker down")
}

func TestTransferUnlock(t *testing.T) {
	ctx := context.Background()
	m, s, f := transferFixture(t)
	f.set("container", upJSON)
	_, err := m.TransferLock(ctx, s.ID, server.Move{ID: testMove})
	check(t, err)
	if err := m.TransferUnlock(ctx, s.ID, otherMove, true); !errors.Is(err, ErrMoving) {
		t.Errorf("another move: %v, want ErrMoving", err)
	}
	f.set("upfail", "x")
	if err := m.TransferUnlock(ctx, s.ID, testMove, true); err == nil {
		t.Error("the failed start is not reported")
	}
	if d, _ := m.Store.Get(s.ID); d.Move != nil {
		t.Error("still locked")
	}
	f.set("upfail", "")
	check(t, m.TransferUnlock(ctx, s.ID, testMove, true))
	if m.Busy(s.ID) {
		t.Error("returned before the operation ended")
	}
	if c, err := m.Docker.Inspect(ctx, s.Container()); err != nil || !c.State.Running {
		t.Errorf("not started again: %+v, %v", c, err)
	}
	select {
	case <-m.wake:
	default:
		t.Error("the scheduler was not woken")
	}

	lockMove(t, m, s.ID, server.MoveMoved)
	_, err = m.Store.Update(s.ID, m.globals(), func(d *server.Server) { d.Suspended = true })
	check(t, err)
	f.set("container", exitedJSON(0))
	check(t, m.TransferUnlock(ctx, s.ID, testMove, true))
	if c, err := m.Docker.Inspect(ctx, s.Container()); !errors.Is(err, docker.ErrNotFound) {
		t.Errorf("a suspended server was started or may start by itself: %+v, %v", c, err)
	}
}

func TestTransferStartAndAbort(t *testing.T) {
	ctx := context.Background()
	stage := func(t *testing.T) (*Manager, *fakeEngine) {
		m, _, f := transferFixture(t)
		check(t, m.TransferPrepare(ctx, newServer("new"), testMove))
		if _, err := m.TransferStart(ctx, "new", testMove); err == nil {
			t.Error("started without a definition")
		}
		check(t, m.TransferCommit(ctx, newServer("new"), testMove))
		return m, f
	}
	t.Run("runs", func(t *testing.T) {
		m, f := stage(t)
		for range 2 {
			if ran, err := m.TransferStart(ctx, "new", testMove); !ran || err != nil {
				t.Fatalf("start = %v, %v", ran, err)
			}
		}
		if n := strings.Count(f.used(), " up -d"); n != 1 {
			t.Errorf("%d starts", n)
		}
		// Even if a recreated container has not run itself.
		f.set("container", createdJSON)
		before := tree(t, m.Store.Dir("new"))
		if err := m.TransferAbort(ctx, "new", testMove); err == nil {
			t.Error("aborted after the server ran")
		}
		if !maps.Equal(before, tree(t, m.Store.Dir("new"))) {
			t.Error("files changed")
		}
	})
	t.Run("never ran", func(t *testing.T) {
		m, f := stage(t)
		f.set("upfail", "x")
		f.set("upstate", createdJSON)
		if ran, err := m.TransferStart(ctx, "new", testMove); ran || err == nil {
			t.Fatalf("start = %v, %v", ran, err)
		}
		check(t, m.TransferAbort(ctx, "new", testMove))
		if m.ServerExists("new") {
			t.Error("the folder is left")
		}
		if _, err := m.Docker.Inspect(ctx, "mc-new"); !errors.Is(err, docker.ErrNotFound) {
			t.Error("the container is left")
		}
	})
	t.Run("ran and failed", func(t *testing.T) {
		m, f := stage(t)
		f.set("upfail", "x")
		f.set("upstate", exitedJSON(1))
		if ran, err := m.TransferStart(ctx, "new", testMove); !ran || err == nil {
			t.Errorf("start = %v, %v", ran, err)
		}
	})
	t.Run("unknown", func(t *testing.T) {
		m, f := stage(t)
		f.with(func() { f.down = true })
		if ran, err := m.TransferStart(ctx, "new", testMove); !ran || err == nil {
			t.Errorf("start = %v, %v; nobody may roll back on a guess", ran, err)
		}
		if err := m.TransferAbort(ctx, "new", testMove); err == nil || errors.Is(err, ErrHasRun) || !m.ServerExists("new") {
			t.Errorf("abort without Docker = %v", err)
		}
	})
	t.Run("ran without a note", func(t *testing.T) {
		m, f := stage(t)
		f.set("container", exitedJSON(0))
		if err := m.TransferAbort(ctx, "new", testMove); !errors.Is(err, ErrHasRun) || !m.ServerExists("new") {
			t.Errorf("abort = %v, want ErrHasRun", err)
		}
	})
}

func TestExportNeedsQuietSource(t *testing.T) {
	ctx := context.Background()
	m, s, f := transferFixture(t)
	lockMove(t, m, s.ID, server.MoveMoving)
	dir := m.Store.DataDir(s)
	mount := func(src string, rw bool) string {
		b, _ := json.Marshal([]map[string]any{{"Names": []string{"/sidecar"}, "Mounts": []map[string]any{{"Type": "bind", "Source": src, "RW": rw}}}})
		return string(b)
	}
	for _, c := range []struct {
		name, list string
		fails      bool
	}{
		{"same folder", mount(dir, true), true},
		{"Docker Desktop", mount("/host_mnt"+dir, true), true},
		{"folder inside", mount(filepath.Join(dir, "world"), true), true},
		{"read only", mount(dir, false), false},
		{"parent", mount(m.Store.Root(), true), false},
		{"similar name", mount(dir+"2", true), false},
		{"the server itself", `[{"Names":["/mc-srv"]}]`, true},
	} {
		f.with(func() { f.list = c.list })
		if err := m.TransferExport(ctx, s.ID, testMove, api.PartData, io.Discard); (err != nil) != c.fails {
			t.Errorf("%s: err = %v", c.name, err)
		}
	}
	f.with(func() { f.list = "[]" })
	check(t, os.Rename(dir, dir+".gone"))
	if err := m.TransferExport(ctx, s.ID, testMove, api.PartData, io.Discard); err == nil {
		t.Error("exported a folder that does not exist")
	}
	_, err := m.Store.Update(s.ID, m.globals(), func(d *server.Server) { d.DataVol = "missing" })
	check(t, err)
	if err := m.TransferExport(ctx, s.ID, testMove, api.PartData, io.Discard); err == nil {
		t.Error("exported a volume that does not exist")
	}
	if _, err := m.TransferSource(ctx, s.ID); err == nil {
		t.Error("measured a volume that does not exist")
	}
}

func TestTransferSourceMeasures(t *testing.T) {
	ctx := context.Background()
	m, s, f := transferFixture(t)
	f.set("container", upJSON)
	dir := m.Store.Dir(s.ID)
	r, err := m.TransferSource(ctx, s.ID)
	check(t, err)
	// motd=x, jar, world and the backup "archive"
	if r.Bytes != 6+3+5+7 || !r.Running || r.ExternalData != "" {
		t.Errorf("source = %+v", r)
	}
	ext := t.TempDir()
	write(t, filepath.Join(ext, "a"), "12")
	_, err = m.Store.Update(s.ID, m.globals(), func(d *server.Server) { d.DataDir = ext })
	check(t, err)
	if r, err := m.TransferSource(ctx, s.ID); err != nil || r.Bytes != 9 || r.ExternalData != ext {
		t.Errorf("source = %+v, %v", r, err)
	}
	if os.Getuid() != 0 {
		_, err = m.Store.Update(s.ID, m.globals(), func(d *server.Server) { d.DataDir = "" })
		check(t, err)
		world := filepath.Join(dir, "data/world")
		check(t, os.Chmod(world, 0))
		t.Cleanup(func() { os.Chmod(world, 0o755) })
		if r, err := m.TransferSource(ctx, s.ID); err == nil {
			t.Errorf("unreadable folder measured as %+v", r)
		}
	}
	f.with(func() { f.down = true })
	if _, err := m.TransferSource(ctx, s.ID); err == nil {
		t.Error("no error without Docker")
	}
}

// Until the move is finished, nobody but the move may touch the server on the target.
func TestStagedServerRefusesOrdinaryUse(t *testing.T) {
	ctx := context.Background()
	m, _, f := transferFixture(t)
	if err := m.TransferPrepare(ctx, newServer("new"), testMove); err != nil {
		t.Fatal(err)
	}
	if err := m.Create(newServer("new")); err == nil {
		t.Error("created a server in the staged folder")
	}
	if err := m.Store.Save(newServer("new"), m.globals()); !errors.Is(err, ErrMoving) {
		t.Errorf("Save into the staged folder = %v", err)
	}
	if _, err := m.Store.Get("new"); !errors.Is(err, server.ErrNotFound) {
		t.Fatalf("the staged folder has a definition: %v", err)
	}
	check(t, m.TransferCommit(ctx, newServer("new"), testMove))
	s, err := m.Store.Get("new")
	check(t, err)
	calls := map[string]func() error{
		"Start":     func() error { return m.Start("new") },
		"Stop":      func() error { return m.Stop("new") },
		"Restart":   func() error { return m.Restart("new") },
		"Apply":     func() error { return m.Apply(s, false, false) },
		"Update":    func() error { return m.ApplyUpdate(s, true, true, false) },
		"Uninstall": func() error { return m.Uninstall("new", RemoveAll) },
		"Backup":    func() error { return m.BackupNow("new", ReasonManual) },
		"WriteFile": func() error { return m.WriteFile(ctx, s, "x", strings.NewReader("x")) },
		"run":       func() error { return m.run("new", server.StatusStarting, func(*Op) error { return nil }) },
		"Lock": func() error {
			_, err := m.TransferLock(ctx, "new", server.Move{ID: otherMove})
			return err
		},
	}
	before, used := tree(t, m.Store.Dir("new")), f.used()
	for name, call := range calls {
		if err := call(); !errors.Is(err, ErrMoving) {
			t.Errorf("%s = %v, want ErrMoving", name, err)
		}
		waitOp(t, m, "new")
	}
	if !maps.Equal(before, tree(t, m.Store.Dir("new"))) || f.used() != used {
		t.Errorf("something was changed: %s", f.used())
	}
	check(t, m.TransferFinish(ctx, "new", testMove))
	check(t, calls["Apply"]())
}

func TestStartIsNotedBefore(t *testing.T) {
	ctx := context.Background()
	stage := func(t *testing.T) (*Manager, *fakeEngine) {
		m, _, f := transferFixture(t)
		check(t, m.TransferPrepare(ctx, newServer("new"), testMove))
		check(t, m.TransferCommit(ctx, newServer("new"), testMove))
		return m, f
	}
	t.Run("removed container", func(t *testing.T) {
		m, f := stage(t)
		f.set("upfail", "x")
		f.set("upstate", exitedJSON(1))
		if ran, _ := m.TransferStart(ctx, "new", testMove); !ran {
			t.Fatal("ran = false")
		}
		if !strings.Contains(f.used(), "noted") {
			t.Error("the run was not noted before the container was started")
		}
		f.set("container", "")
		f.set("upstate", createdJSON)
		if ran, err := m.TransferStart(ctx, "new", testMove); !ran || err == nil {
			t.Errorf("start after the container was removed = %v, %v", ran, err)
		}
		if err := m.TransferAbort(ctx, "new", testMove); !errors.Is(err, ErrHasRun) {
			t.Errorf("abort of a world that was played = %v, want ErrHasRun", err)
		}
	})
	t.Run("crash during the start", func(t *testing.T) {
		m, f := stage(t)
		write(t, filepath.Join(m.Store.Dir("new"), ".cubeherd-move-ran"), "")
		f.set("container", createdJSON)
		if err := m.TransferAbort(ctx, "new", testMove); !errors.Is(err, ErrHasRun) {
			t.Errorf("abort although it may have run = %v, want ErrHasRun", err)
		}
		if ran, err := m.TransferStart(ctx, "new", testMove); !ran || err != nil {
			t.Errorf("start = %v, %v", ran, err)
		}
		if c, _ := m.Docker.Inspect(ctx, "mc-new"); c == nil || !c.State.Running {
			t.Error("the server was not started")
		}
	})
	t.Run("no container at all", func(t *testing.T) {
		m, f := stage(t)
		f.set("upfail", "x")
		if ran, err := m.TransferStart(ctx, "new", testMove); ran || err == nil {
			t.Errorf("start = %v, %v", ran, err)
		}
		check(t, m.TransferAbort(ctx, "new", testMove))
	})
}

func TestExportNoticesLateWriters(t *testing.T) {
	ctx := context.Background()
	for name, hook := range map[string]func(m *Manager, s *server.Server, f *fakeEngine){
		"writer": func(m *Manager, s *server.Server, f *fakeEngine) {
			f.list = `[{"Names":["/late"],"Mounts":[{"Type":"bind","Source":"` + m.Store.DataDir(s) + `","RW":true}]}]`
		},
		"server ran and stopped": func(_ *Manager, _ *server.Server, f *fakeEngine) {
			f.set("container", strings.Replace(exitedJSON(0), "2026-01-01", "2026-01-02", 1))
		},
	} {
		t.Run(name, func(t *testing.T) {
			m, s, f := transferFixture(t)
			f.set("container", exitedJSON(0))
			lockMove(t, m, s.ID, server.MoveMoving)
			check(t, m.TransferExport(ctx, s.ID, testMove, api.PartData, io.Discard))
			// The fake docker command prints this as the stream, and the test reacts to it.
			f.set("hook", "#!/bin/sh\necho data\n")
			check(t, os.Chmod(filepath.Join(f.dir, "hook"), 0o755))
			err := m.TransferExport(ctx, s.ID, testMove, api.PartData, writerFunc(func(p []byte) (int, error) {
				f.with(func() { hook(m, s, f) })
				return len(p), nil
			}))
			if err == nil {
				t.Error("not noticed")
			}
		})
	}
}

// A copy of a server folder made by hand still names the original in its definition.
func TestHandMadeCopyNeverTouchesTheOriginal(t *testing.T) {
	ctx := context.Background()
	m, s, f := transferFixture(t)
	f.set("container", upJSON)
	lockMove(t, m, s.ID, server.MoveMoved)
	check(t, os.CopyFS(m.Store.Dir("copy"), os.DirFS(m.Store.Dir(s.ID))))
	_, err := m.Store.Update(s.ID, m.globals(), func(d *server.Server) { d.Move = nil })
	check(t, err)
	before := tree(t, m.Store.Root())
	calls := map[string]func() error{
		"delete": func() error { return m.TransferDelete(ctx, "copy", testMove) },
		"unlock": func() error { return m.TransferUnlock(ctx, "copy", testMove, true) },
		"moved":  func() error { return m.TransferMoved(ctx, "copy", testMove) },
	}
	for name, call := range calls {
		if call() == nil {
			t.Errorf("%s accepted the copy", name)
		}
	}
	def := filepath.Join(m.Store.Dir("copy"), "cubeherd.json")
	b, err := os.ReadFile(filepath.Join(m.Store.Dir(s.ID), "cubeherd.json"))
	check(t, err)
	check(t, os.WriteFile(def, b, 0o600)) // a copy that is not locked
	before["/servers/copy/cubeherd.json"] = string(b)
	if _, err := m.TransferLock(ctx, "copy", server.Move{ID: testMove}); err == nil {
		t.Error("lock accepted the copy")
	}
	for _, mode := range []string{RemoveAll, RemoveKeepData} {
		if err := m.Uninstall("copy", mode); err == nil {
			t.Errorf("uninstall %s accepted the copy", mode)
		}
		waitOp(t, m, "copy")
	}
	if !maps.Equal(before, tree(t, m.Store.Root())) || strings.TrimSpace(f.used()) != "" {
		t.Errorf("something was changed: %s", f.used())
	}
}

func TestLockedServerStaysDownAfterReboot(t *testing.T) {
	ctx := context.Background()
	for name, state := range map[string]string{"running": upJSON, "stopped": exitedJSON(0)} {
		for _, start := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, start %v", name, start), func(t *testing.T) {
				m, s, f := transferFixture(t)
				_, err := m.Store.Update(s.ID, m.globals(), func(d *server.Server) { d.Autostart = true })
				check(t, err)
				f.set("container", state)
				f.stopped = strings.Replace(exitedJSON(0), "unless-stopped", "no", 1)
				_, err = m.TransferLock(ctx, s.ID, server.Move{ID: testMove})
				check(t, err)
				policy := func(want string) {
					t.Helper()
					if c, err := m.Docker.Inspect(ctx, s.Container()); err != nil || c.HostConfig.RestartPolicy.Name != want {
						t.Errorf("restart policy = %+v, %v, want %s", c, err, want)
					}
				}
				policy("no")
				check(t, m.TransferUnlock(ctx, s.ID, testMove, start))
				if start {
					policy("unless-stopped") // of the new container
				} else {
					noContainer(t, m, s)
				}
			})
		}
	}
}

func TestStopOrder(t *testing.T) {
	m, s, f := transferFixture(t)
	f.set("container", upJSON)
	f.byRCON = exitedJSON(0)
	_, err := m.TransferLock(context.Background(), s.ID, server.Move{ID: testMove})
	check(t, err)
	last := -1
	for _, step := range []string{"policy no", "exec rcon-cli save-all flush", "exec rcon-cli stop"} {
		if i := strings.Index(f.used(), step); i <= last {
			t.Errorf("%q is missing or too early in:\n%s", step, f.used())
		} else {
			last = i
		}
	}
	if strings.Contains(f.used(), "/stop") {
		t.Error("Docker stopped a server that stopped by itself")
	}
}

func TestPortConflictSeesUnreadableDefinition(t *testing.T) {
	m, s, _ := transferFixture(t)
	ctx := context.Background()
	check(t, os.Mkdir(m.Store.Dir("lost+found"), 0o755))
	if _, err := m.TransferCheck(ctx, api.TransferCheck{Server: newServer("new")}); err != nil {
		t.Errorf("a folder without a definition: %v", err)
	}
	write(t, filepath.Join(m.Store.Dir(s.ID), "cubeherd.json"), "{")
	if r, err := m.TransferCheck(ctx, api.TransferCheck{Server: newServer("new")}); err == nil {
		t.Errorf("the port of a damaged server counts as free: %+v", r)
	}
}

func TestDeleteLeftovers(t *testing.T) {
	ctx := context.Background()
	m, s, _ := transferFixture(t)
	check(t, os.Mkdir(m.Store.Dir("gone"), 0o755))
	check(t, m.TransferDelete(ctx, "gone", testMove))
	if m.ServerExists("gone") {
		t.Error("the empty folder is left")
	}
	// A server folder that is a link to another disk: only the link goes.
	real := filepath.Join(t.TempDir(), "real")
	check(t, os.Rename(m.Store.Dir(s.ID), real))
	check(t, os.Symlink(real, m.Store.Dir(s.ID)))
	before := tree(t, real)
	check(t, m.Store.RemoveDir(s.ID))
	if _, err := os.Lstat(m.Store.Dir(s.ID)); err == nil || !maps.Equal(before, tree(t, real)) {
		t.Error("the link was followed or is left")
	}
}

func TestPrepareAfterCrash(t *testing.T) {
	ctx := context.Background()
	m, _, _ := transferFixture(t)
	servers := filepath.Join(m.Store.Root(), "servers")
	write(t, filepath.Join(servers, ".cubeherd-tmp-new", server.MoveMarker), otherMove)
	check(t, m.TransferPrepare(ctx, newServer("new"), testMove))
	entries, err := os.ReadDir(servers)
	check(t, err)
	if len(entries) != 2 {
		t.Errorf("leftovers: %v", entries)
	}
	check(t, m.TransferAbort(ctx, "new", testMove))
	// Not even an empty folder is replaced.
	check(t, os.Mkdir(m.Store.Dir("new"), 0o700))
	if err := m.TransferPrepare(ctx, newServer("new"), testMove); err == nil {
		t.Error("an existing folder was replaced")
	}
	if entries, _ := os.ReadDir(m.Store.Dir("new")); len(entries) > 0 {
		t.Error("the foreign folder was changed")
	}
}

// A deletion that fails halfway leaves no server behind, only a folder that the same move can remove.
func TestFailedAbortCanBeRepeated(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores permissions")
	}
	ctx := context.Background()
	m, _, _ := transferFixture(t)
	check(t, m.TransferPrepare(ctx, newServer("new"), testMove))
	check(t, m.TransferCommit(ctx, newServer("new"), testMove))
	world := filepath.Join(m.Store.Dir("new"), "data/world")
	write(t, filepath.Join(world, "level.dat"), "world")
	check(t, os.Chmod(world, 0o555))
	t.Cleanup(func() { os.Chmod(world, 0o755) })
	for range 2 {
		if err := m.TransferAbort(ctx, "new", testMove); err == nil || errors.Is(err, ErrHasRun) {
			t.Fatalf("abort = %v, want the failed deletion", err)
		}
		if _, err := m.Server("new"); !errors.Is(err, server.ErrNotFound) {
			t.Fatalf("half a server is left: %v", err)
		}
	}
	check(t, os.Chmod(world, 0o755))
	check(t, m.TransferAbort(ctx, "new", testMove))
	if m.ServerExists("new") {
		t.Error("the folder is left")
	}
}

// An agent that died while locking leaves a running server behind. Unlocking restarts it as gently as the lock stops it.
func TestUnlockStopsRunningServerCleanly(t *testing.T) {
	ctx := context.Background()
	m, s, f := transferFixture(t)
	f.set("container", upJSON)
	f.byRCON = exitedJSON(0)
	lockMove(t, m, s.ID, server.MoveMoving)
	check(t, m.TransferUnlock(ctx, s.ID, testMove, true))
	u := f.used()
	flush, stop := strings.Index(u, "exec rcon-cli save-all flush"), strings.Index(u, "exec rcon-cli stop")
	if flush < 0 || stop < flush || !strings.Contains(u, " up -d") || strings.Contains(u, "/stop") {
		t.Errorf("calls:\n%s", u)
	}
	if c, err := m.Docker.Inspect(ctx, s.Container()); err != nil || !c.State.Running {
		t.Errorf("not running: %+v, %v", c, err)
	}
}

func noContainer(t *testing.T, m *Manager, s *server.Server) {
	t.Helper()
	if c, err := m.Docker.Inspect(context.Background(), s.Container()); !errors.Is(err, docker.ErrNotFound) {
		t.Errorf("container = %+v, %v; Docker could start it after a reboot", c, err)
	}
	if b, err := os.ReadFile(filepath.Join(m.Store.DataDir(s), "world/level.dat")); err != nil || string(b) != "world" {
		t.Errorf("the world is gone: %q, %v", b, err)
	}
}

// What is released without a start must not start by itself either, and nothing is released halfway.
func TestUnlockLeavesNothingToRestart(t *testing.T) {
	ctx := context.Background()
	t.Run("lock kept until the container is gone", func(t *testing.T) {
		for _, start := range []bool{true, false} {
			m, s, f := transferFixture(t)
			f.set("container", exitedJSON(0))
			lockMove(t, m, s.ID, server.MoveMoved)
			f.with(func() { f.badPol, f.badRm = true, true })
			if err := m.TransferUnlock(ctx, s.ID, testMove, start); err == nil {
				t.Error("no error")
			}
			if d, err := m.Store.Get(s.ID); err != nil || d.Move == nil {
				t.Errorf("start %v: the lock was dropped before the container was ready: %v", start, err)
			}
			f.with(func() { f.badPol, f.badRm = false, false })
			check(t, m.TransferUnlock(ctx, s.ID, testMove, start))
			if !start {
				noContainer(t, m, s)
			}
		}
	})
	t.Run("repeated without a lock", func(t *testing.T) {
		m, s, f := transferFixture(t)
		f.set("container", exitedJSON(0))
		lockMove(t, m, s.ID, server.MoveMoving)
		f.set("upfail", "x")
		f.set("upstate", exitedJSON(0))
		if err := m.TransferUnlock(ctx, s.ID, testMove, true); err == nil {
			t.Fatal("the failed start is not reported")
		}
		check(t, m.TransferUnlock(ctx, s.ID, testMove, false))
		noContainer(t, m, s)
	})
	t.Run("suspended", func(t *testing.T) {
		m, s, f := transferFixture(t)
		_, err := m.Store.Update(s.ID, m.globals(), func(d *server.Server) { d.Suspended = true })
		check(t, err)
		f.set("container", exitedJSON(0))
		lockMove(t, m, s.ID, server.MoveMoving)
		check(t, m.TransferUnlock(ctx, s.ID, testMove, true))
		noContainer(t, m, s)
	})
	t.Run("running", func(t *testing.T) { // it is not ours to stop
		m, s, f := transferFixture(t)
		f.set("container", strings.Replace(upJSON, "unless-stopped", "no", 1))
		_, err := m.Store.Update(s.ID, m.globals(), func(d *server.Server) { d.Autostart = true })
		check(t, err)
		lockMove(t, m, s.ID, server.MoveMoving)
		f.with(func() { f.badPol = true })
		if err := m.TransferUnlock(ctx, s.ID, testMove, false); err == nil {
			t.Error("no error")
		}
		if d, err := m.Store.Get(s.ID); err != nil || d.Move == nil {
			t.Error("the lock was dropped before the policy was restored")
		}
		f.with(func() { f.badPol = false })
		check(t, m.TransferUnlock(ctx, s.ID, testMove, false))
		if c, err := m.Docker.Inspect(ctx, s.Container()); err != nil || !c.State.Running || c.HostConfig.RestartPolicy.Name != "unless-stopped" {
			t.Errorf("container = %+v, %v", c, err)
		}
	})
}

func TestFinishAfterCrash(t *testing.T) {
	ctx := context.Background()
	m, _, _ := transferFixture(t)
	check(t, m.TransferPrepare(ctx, newServer("new"), testMove))
	check(t, m.TransferCommit(ctx, newServer("new"), testMove))
	// The marker cannot be removed: everything else must still be there, above all the note about the first start.
	ran := filepath.Join(m.Store.Dir("new"), moveRan)
	write(t, ran, "")
	if os.Getuid() != 0 {
		check(t, os.Chmod(m.Store.Dir("new"), 0o555))
		t.Cleanup(func() { os.Chmod(m.Store.Dir("new"), 0o755) })
		if err := m.TransferFinish(ctx, "new", testMove); err == nil {
			t.Error("no error")
		}
		check(t, os.Chmod(m.Store.Dir("new"), 0o755))
	}
	check(t, os.Remove(filepath.Join(m.Store.Dir("new"), server.MoveMarker))) // crash after the first step
	check(t, m.TransferFinish(ctx, "new", testMove))
	for n := range tree(t, m.Store.Dir("new")) {
		if strings.HasPrefix(n, "/.cubeherd-move") {
			t.Errorf("%s is left", n)
		}
	}
}

func TestAbortRemovesOwnNetwork(t *testing.T) {
	ctx := context.Background()
	for _, stuck := range []bool{false, true} {
		m, _, f := transferFixture(t)
		check(t, m.TransferPrepare(ctx, newServer("new"), testMove))
		f.with(func() { f.badNet = stuck })
		if err := m.TransferAbort(ctx, "new", testMove); err != nil || m.ServerExists("new") {
			t.Errorf("abort with a stuck network (%v) = %v", stuck, err)
		}
		if n := strings.Count(f.used(), "/networks/"); n != 1 || !strings.Contains(f.used(), "DELETE /networks/mc-new_default") {
			t.Errorf("networks:\n%s", f.used())
		}
	}
}

// A container that only has the server's name is not ours to stop, change or remove.
func TestForeignContainerIsLeftAlone(t *testing.T) {
	ctx := context.Background()
	m, s, f := transferFixture(t)
	f.set("container", foreign(upJSON))
	if _, err := m.TransferLock(ctx, s.ID, server.Move{ID: testMove}); err == nil || !strings.Contains(err.Error(), "mc-srv") {
		t.Errorf("lock = %v, want an error that names the container", err)
	}
	if d, err := m.Store.Get(s.ID); err != nil || d.Move != nil {
		t.Errorf("locked: %+v, %v", d, err)
	}
	for _, state := range []string{upJSON, exitedJSON(0)} {
		for _, start := range []bool{true, false} {
			f.set("container", foreign(state))
			f.set("upfail", "x") // the name is taken
			lockMove(t, m, s.ID, server.MoveMoving)
			if err := m.TransferUnlock(ctx, s.ID, testMove, start); (err != nil) != start {
				t.Errorf("unlock, start %v = %v", start, err)
			}
			if d, err := m.Store.Get(s.ID); err != nil || d.Move != nil {
				t.Errorf("start %v: still locked: %v", start, err)
			}
		}
	}
	f.set("container", "")
	check(t, m.TransferPrepare(ctx, newServer("new"), testMove))
	check(t, m.TransferCommit(ctx, newServer("new"), testMove))
	f.set("container", foreign(upJSON))
	if ran, err := m.TransferStart(ctx, "new", testMove); ran || err == nil {
		t.Errorf("start = %v, %v; the running container is not the server", ran, err)
	}
	check(t, m.TransferAbort(ctx, "new", testMove))
	if m.ServerExists("new") {
		t.Error("the staged folder is left")
	}
	lockMove(t, m, s.ID, server.MoveMoved)
	check(t, m.TransferDelete(ctx, s.ID, testMove))
	if u := f.used(); strings.Contains(u, "/containers/c1") || strings.Contains(u, "/containers/mc-srv/") || strings.Contains(u, "/containers/mc-new/") || strings.Contains(u, "DELETE /containers/mc-srv\n") || strings.Contains(u, " down") {
		t.Errorf("the container was touched:\n%s", u)
	}
}

// A lock request that was held up in the network must not lock a server whose move is over.
func TestLateLockIsRefused(t *testing.T) {
	ctx := context.Background()
	m, s, f := transferFixture(t)
	f.set("container", upJSON)
	refused := func(move, when string) {
		t.Helper()
		if _, err := m.TransferLock(ctx, s.ID, server.Move{ID: move}); err == nil {
			t.Errorf("%s: locked", when)
		}
		if d, err := m.Store.Get(s.ID); err != nil || d.Move != nil {
			t.Errorf("%s: %+v, %v", when, d, err)
		}
	}
	check(t, m.TransferUnlock(ctx, s.ID, testMove, false)) // nothing was locked
	refused(testMove, "never locked")
	if strings.Contains(f.used(), "stop") {
		t.Errorf("the server was stopped:\n%s", f.used())
	}
	_, err := m.TransferLock(ctx, s.ID, server.Move{ID: otherMove})
	check(t, err)
	if err := m.TransferUnlock(ctx, s.ID, "aaaaaaaaaaaaaaaa", false); !errors.Is(err, ErrMoving) {
		t.Errorf("unlock by a third move = %v", err)
	}
	check(t, m.TransferUnlock(ctx, s.ID, otherMove, true))
	for _, move := range []string{testMove, otherMove, "aaaaaaaaaaaaaaaa"} {
		refused(move, "after the end of "+move)
	}

	// The note neither travels nor gets in the way.
	if list, err := m.Store.ListStrict(); err != nil || len(list) != 1 {
		t.Errorf("List = %v, %v", list, err)
	}
	third := "bbbbbbbbbbbbbbbb"
	_, err = m.TransferLock(ctx, s.ID, server.Move{ID: third})
	check(t, err)
	var buf bytes.Buffer
	check(t, m.TransferExport(ctx, s.ID, third, api.PartBackups, &buf))
	f.set("container", "") // the fake has only one, and the target's name must be free
	check(t, m.TransferPrepare(ctx, newServer("new"), third))
	check(t, m.TransferImport(ctx, "new", third, api.PartBackups, &buf))
	for n := range tree(t, m.Store.Dir("new")) {
		if strings.Contains(n, "ended") {
			t.Errorf("%s was copied", n)
		}
	}
	check(t, m.TransferUnlock(ctx, s.ID, third, false))
	check(t, m.Uninstall(s.ID, RemoveAll))
	waitOp(t, m, s.ID)
	if m.ServerExists(s.ID) {
		t.Error("uninstall left the folder")
	}
}

// The slot is taken before anything else, so an unlock that comes later cannot miss a lock that is being set.
func TestLockTakesSlotFirst(t *testing.T) {
	ctx := context.Background()
	m, s, f := transferFixture(t)
	f.set("container", exitedJSON(0))
	// Reading the definition hangs, as it does while the store deletes a large folder.
	def := filepath.Join(m.Store.Dir(s.ID), "cubeherd.json")
	b, err := os.ReadFile(def)
	check(t, err)
	check(t, os.Rename(def, def+".real"))
	if err := syscall.Mkfifo(def, 0o600); err != nil {
		t.Skip("mkfifo: ", err)
	}
	res := make(chan error, 1)
	go func() { _, err := m.TransferLock(ctx, s.ID, server.Move{ID: testMove}); res <- err }()
	pipe, err := os.OpenFile(def, os.O_WRONLY, 0) // returns once it is being read
	check(t, err)
	if m.opStatus(s.ID) != server.StatusMoving {
		t.Error("the slot is not taken")
	}
	check(t, os.Rename(def+".real", def))
	f.mu.Lock() // now Docker does not answer
	_, err = pipe.Write(b)
	check(t, errors.Join(err, pipe.Close()))
	if err := m.TransferUnlock(ctx, s.ID, testMove, false); !errors.Is(err, ErrBusy) {
		t.Errorf("unlock while the lock is being set = %v, want ErrBusy", err)
	}
	f.mu.Unlock()
	if err := <-res; err == nil {
		t.Error("locked although the move was ended meanwhile")
	}
	if d, err := m.Server(s.ID); err != nil || d.Move != nil {
		t.Errorf("locked: %+v, %v", d, err)
	}
	check(t, m.TransferUnlock(ctx, s.ID, testMove, false))
}

func TestTarErrorsAreShort(t *testing.T) {
	var h headBuffer
	fmt.Fprint(&h, "tar: ./a: Wrote only 6656 of 10240 bytes\ntar: ./b: Cannot write: No space left on device\n")
	if got := h.first(3); strings.Contains(got, "…") || strings.Count(got, "\n") != 1 {
		t.Errorf("two lines must stay as they are: %q", got)
	}
	fmt.Fprint(&h, strings.Repeat("tar: ./c: Cannot mkdir: No space left on device\n", 500))
	got := h.first(3)
	if lines := strings.Split(got, "\n"); len(lines) != 4 || lines[3] != "…" || !strings.Contains(got, "./b: Cannot write") {
		t.Errorf("want three lines and an ellipsis, got %q", got)
	}
	if got := (&headBuffer{}).first(3); got != "" {
		t.Errorf("empty output gave %q", got)
	}
}
