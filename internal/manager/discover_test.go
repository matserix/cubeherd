package manager

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"cubeherd/internal/docker"
	"cubeherd/internal/server"
)

// A folder scan runs in a container of the server's image. It must not be offered for import meanwhile,
// unlike a container that is only named like one.
func TestDiscoverSkipsHelpers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/containers/json") {
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, `[{"Id":"1","Names":["/mc-t.size-123"],"Image":"`+server.Image+`:java21","Labels":{"`+helperLabel+`":""}},
			{"Id":"2","Names":["/mc-t.backup2"],"Image":"`+server.Image+`"},
			{"Id":"3","Names":["/mine"],"Image":"`+server.Image+`"}]`)
	}))
	defer srv.Close()
	t.Setenv("DOCKER_HOST", "tcp://"+strings.TrimPrefix(srv.URL, "http://"))
	dc, err := docker.New()
	check(t, err)
	m, s, _ := hostServer(t)
	m.Docker = dc
	check(t, m.Store.Save(s, server.Globals{}))
	got := m.Discover(context.Background())
	if len(got) != 2 || got[0].Name != "mc-t.backup2" || got[1].Name != "mine" {
		t.Errorf("Discover = %+v", got)
	}
}
