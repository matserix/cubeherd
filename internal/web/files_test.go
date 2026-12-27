package web

import (
	"context"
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
		if tc.del == "my world" && !strings.Contains(body, "my world/</button>") {
			t.Errorf("parent folder not listed:\n%s", body)
		}
		if got := strings.Contains(body, `id="file-editor"`); got != tc.closed {
			t.Errorf("delete %q with %q open: editor closed = %v, want %v", tc.del, tc.open, got, tc.closed)
		}
	}
}
