package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"cubeherd/internal/access"
	"cubeherd/internal/api"
	"cubeherd/internal/config"
	"cubeherd/internal/nodes"
	"cubeherd/internal/server"
	"cubeherd/internal/sources"
)

// treeHost is a fake node whose servers have a small file tree: path of a folder -> its entries.
type treeHost struct {
	fakeHost
	tree    map[string][]api.Entry
	removed []string
	sizes   map[string]map[string]int64 // like tree; a missing folder is an error
	asked   []string
}

func (f *treeHost) FolderSizes(_ context.Context, _ *server.Server, rel string) (map[string]int64, error) {
	f.asked = append(f.asked, rel)
	if s, ok := f.sizes[rel]; ok {
		return s, nil
	}
	return nil, errors.New("not readable")
}

func (f *treeHost) List(_ context.Context, _ *server.Server, rel string) ([]api.Entry, bool, error) {
	return f.tree[rel], false, nil
}

func (f *treeHost) Remove(_ context.Context, _ *server.Server, rel string) error {
	f.removed = append(f.removed, rel)
	return nil
}

func newFilesDashboard(t *testing.T) (*dashboard, *access.Store, *treeHost) {
	t.Helper()
	cfg, err := config.Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg.Update(func(s *config.Settings) { s.PasswordHash, s.Language = "x", "en" })
	h := &treeHost{fakeHost: fakeHost{prefix: "loc"}, tree: map[string][]api.Entry{
		"":          {{Name: "my world", Dir: true}},
		"my world":  {{Name: "region", Dir: true}, {Name: "level.dat", Size: 3}},
		"my world2": {},
	}}
	app, err := New(nodes.New(cfg, h, "dev"), sources.New(func() string { return "" }), cfg, t.TempDir(), ":0")
	if err != nil {
		t.Fatal(err)
	}
	d := &dashboard{app: app, h: app.Handler(), cfg: cfg}
	if err := app.openAccounts(); err != nil {
		t.Fatal(err)
	}
	st := app.store()
	t.Cleanup(func() { st.Close() })
	return d, st, h
}

func TestOpenFolderCanBeDeletedWithTheRightToWrite(t *testing.T) {
	d, st, _ := newFilesDashboard(t)
	giveRole(t, st, addUser(t, st, "op"), access.RoleOperator, access.Scope{Level: access.LevelGlobal})
	giveRole(t, st, addUser(t, st, "viewer"), access.RoleViewer, access.Scope{Level: access.LevelGlobal})
	for _, c := range []struct {
		user, path string
		want       bool
	}{{"op", "my world", true}, {"op", "", false}, {"viewer", "my world", false}} {
		rec := d.as(d.cookieFor(t, st, c.user), "GET", "/servers/loc-one/files/list?path="+url.QueryEscape(c.path), nil, true)
		if rec.Code != http.StatusOK && c.user == "op" {
			t.Fatalf("%s %q: status %d", c.user, c.path, rec.Code)
		}
		if got := strings.Contains(rec.Body.String(), "/files/delete"); got != c.want {
			t.Errorf("%s in %q: delete button = %v, want %v\n%s", c.user, c.path, got, c.want, rec.Body)
		}
	}
}

func TestDeletingAFolderShowsItsParentAndClosesOnlyFilesInside(t *testing.T) {
	d, st, h := newFilesDashboard(t)
	giveRole(t, st, addUser(t, st, "op"), access.RoleOperator, access.Scope{Level: access.LevelGlobal})
	c := d.cookieFor(t, st, "op")
	for _, tc := range []struct {
		del, open string
		closed    bool
	}{
		{"my world", "my world/level.dat", true}, // saving it again would bring the folder back
		{"my world/level.dat", "my world/level.dat", true},
		{"my world", "my world2/level.dat", false},
		{"my world", "server.properties", false}, // may hold unsaved changes
		{"my world", "", false},
	} {
		h.removed = nil
		rec := d.as(c, "POST", "/servers/loc-one/files/delete", url.Values{"path": {tc.del}, "open": {tc.open}}, true)
		if len(h.removed) != 1 || h.removed[0] != tc.del {
			t.Fatalf("removed %q, want %q", h.removed, tc.del)
		}
		body := rec.Body.String()
		if tc.del == "my world" && !strings.Contains(body, "my world/</span>") {
			t.Errorf("parent folder not listed:\n%s", body)
		}
		if got := strings.Contains(body, `id="file-editor"`); got != tc.closed {
			t.Errorf("delete %q with %q open: editor closed = %v, want %v", tc.del, tc.open, got, tc.closed)
		}
	}
}

func TestFolderSizesFillTheRowsOfTheirOwnFolder(t *testing.T) {
	d, st, h := newFilesDashboard(t)
	giveRole(t, st, addUser(t, st, "op"), access.RoleOperator, access.Scope{Level: access.LevelGlobal})
	addUser(t, st, "nobody")
	c := d.cookieFor(t, st, "op")
	h.tree["a"] = []api.Entry{{Name: "same", Dir: true}, {Name: "empty", Dir: true}, {Name: "secret", Dir: true}, {Name: "f.txt", Size: 2048}}
	h.tree["b"] = []api.Entry{{Name: "same", Dir: true}}
	h.tree["files"] = []api.Entry{{Name: "f.txt", Size: 2048}}
	h.sizes = map[string]map[string]int64{"a": {"same": 3 << 20, "empty": 0}}
	get := func(kind, path string) string {
		rec := d.as(c, "GET", "/servers/loc-one/files/"+kind+"?path="+url.QueryEscape(path), nil, true)
		if rec.Code != http.StatusOK || rec.Header().Get("HX-Trigger") != "" {
			t.Fatalf("%s %q: status %d, %v", kind, path, rec.Code, rec.Header())
		}
		return rec.Body.String()
	}

	list := get("list", "a")
	if len(h.asked) != 0 {
		t.Error("the list waits for the sizes")
	}
	if n := strings.Count(list, `class="sz wait" data-wait`); n != 3 || !strings.Contains(list, "Calculating size …") || !strings.Contains(list, `<span class="sz">2.0 KB</span>`) {
		t.Errorf("%d waiting folders:\n%s", n, list)
	}
	if !strings.Contains(list, `/files/sizes?path=a"`) {
		t.Errorf("the list does not ask for sizes:\n%s", list)
	}
	if out := get("list", "files"); strings.Contains(out, "/files/sizes") {
		t.Errorf("sizes requested without a folder:\n%s", out)
	}

	sizes := get("sizes", "a")
	same, empty, secret := sizeID("loc-one", "a/same"), sizeID("loc-one", "a/empty"), sizeID("loc-one", "a/secret")
	for _, want := range []string{
		`<span class="sz" id="` + same + `" hx-swap-oob="true">3.0 MB</span>`,
		`<span class="sz" id="` + empty + `" hx-swap-oob="true">0 B</span>`,
	} {
		if !strings.Contains(sizes, want) {
			t.Errorf("%s missing in %s", want, sizes)
		}
	}
	for _, id := range []string{same, empty, secret} {
		if !strings.Contains(list, `id="`+id+`"`) {
			t.Errorf("no row %s", id)
		}
	}
	if strings.Contains(sizes, secret) {
		t.Error("an unknown size was answered")
	}
	// A late answer for a must not fill the folder of the same name in b.
	if other := get("list", "b"); strings.Contains(other, same) {
		t.Error("rows of different folders share an id")
	}
	// An error is an empty answer, not a "request failed" message.
	if out := strings.TrimSpace(get("sizes", "gone")); out != "" {
		t.Errorf("sizes of an unreadable folder = %q", out)
	}
	h.asked = nil
	get("sizes", "../../etc")
	if rec := d.as(d.cookieFor(t, st, "nobody"), "GET", "/servers/loc-one/files/sizes?path=a", nil, true); strings.Contains(rec.Body.String(), "sz-") || len(h.asked) != 1 || h.asked[0] != "etc" {
		t.Errorf("without the right: %q, asked %q", rec.Body, h.asked)
	}
}

func TestFolderSizesStayOnTheNode(t *testing.T) {
	d := newDashboard(t, true)
	b := *d.app
	b.NodeID, b.NodeName = "vps", "VPS"
	out, err := b.renderString("server", "fileTree", treeData{ID: "atm", Path: "a b", Entries: []api.Entry{{Name: "x", Dir: true}}})
	if err != nil || !strings.Contains(out, `hx-get="/n/vps/s/atm/files/sizes?path=a&#43;b"`) {
		t.Errorf("sizes are not asked from the node: %v\n%s", err, out)
	}
}
