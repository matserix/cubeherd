package web

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"cubeherd/internal/access"
	"cubeherd/internal/api"
	"cubeherd/internal/config"
	"cubeherd/internal/i18n"
	"cubeherd/internal/manager"
	"cubeherd/internal/migrate"
	"cubeherd/internal/server"
)

// ---------------- fakeHost: what moves need ----------------

func (f *fakeHost) View(_ context.Context, s *server.Server, _ bool) api.View {
	v := api.View{S: s, Status: server.StatusRunning, MaxPlayers: 20}
	if s.Move != nil {
		v.Status = server.StatusMoving
		if s.Move.Phase == server.MoveMoved {
			v.Status = server.StatusMoved
		}
	}
	return v
}
func (f *fakeHost) DiskUsage(*server.Server) int64               { return 0 }
func (f *fakeHost) PortTaken(port int, _ string) bool            { return port == f.taken }
func (f *fakeHost) Paths(*server.Server) api.Paths               { return api.Paths{DataDir: "/srv/x"} }
func (f *fakeHost) BackupHealth(*server.Server, bool) api.Health { return api.Health{} }

func (f *fakeHost) Remove(_ context.Context, s *server.Server, _ string) error {
	if s.Move != nil {
		return manager.ErrMoving
	}
	return nil
}

func (f *fakeHost) called(step, id, move string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, strings.TrimSpace(step+" "+id+" "+move))
}

// log returns the calls that change something.
func (f *fakeHost) log() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func (f *fakeHost) TransferSource(context.Context, string) (api.TransferSource, error) {
	return api.TransferSource{Bytes: 3 << 30, Running: true}, nil
}
func (f *fakeHost) TransferCheck(_ context.Context, c api.TransferCheck) (api.TransferReport, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.check = c
	return f.report, nil
}

// TransferPrepare never ends on its own, so a started move stays in its first step.
func (f *fakeHost) TransferPrepare(ctx context.Context, s *server.Server, move string) error {
	f.called("prepare", s.ID, "")
	<-ctx.Done()
	return ctx.Err()
}
func (f *fakeHost) TransferAbort(_ context.Context, id, move string) error { return nil }
func (f *fakeHost) TransferUnlock(_ context.Context, id, move string, start bool) error {
	f.called("unlock", id, move)
	f.mu.Lock()
	defer f.mu.Unlock()
	if s := f.servers[id]; s != nil {
		s.Move = nil
	}
	return nil
}
func (f *fakeHost) TransferDelete(_ context.Context, id, move string) error {
	f.called("delete", id, move)
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.servers, id)
	return nil
}

// ---------------- Set-up ----------------

func moveServer(id string, mv *server.Move) *server.Server {
	return &server.Server{ID: id, Name: "Survival", Kind: server.KindSoftware, Type: "PAPER", Version: "1.21.4", MemoryGB: 4, Port: 25565, Move: mv}
}

func oldCopy(move, to, toName string) *server.Move {
	return &server.Move{ID: move, Phase: server.MoveMoved, To: to, ToName: toName}
}

func hostWith(servers ...*server.Server) *fakeHost {
	f := &fakeHost{servers: map[string]*server.Server{}}
	for _, s := range servers {
		f.servers[s.ID] = s
	}
	return f
}

// moveRig is a dashboard with the local node (the default one) and the remote node "vps".
type moveRig struct {
	*dashboard
	local, vps *fakeHost
	agent      *http.Server
	extra      map[string]any // fields of the stored jobs that only the runner knows, for seed
}

func newMoveRig(t *testing.T, local, vps *fakeHost, jobs ...migrate.Job) *moveRig {
	t.Helper()
	addr, fp, srv := startAgent(t, vps, "tok")
	d := dashboardOn(t, local, config.Node{ID: "vps", Name: "VPS", Addr: addr, Token: "tok", Fingerprint: fp})
	r := &moveRig{dashboard: d, local: local, vps: vps, agent: srv}
	r.seed(t, jobs...)
	d.reg.Refresh(context.Background(), false, 0)
	return r
}

// seed gives the dashboard a runner that knows jobs and does not work on them.
func (r *moveRig) seed(t *testing.T, jobs ...migrate.Job) {
	t.Helper()
	var list []map[string]any
	for _, j := range jobs {
		b, _ := json.Marshal(j)
		m := map[string]any{}
		_ = json.Unmarshal(b, &m)
		m["Good"] = j.State == migrate.StateDone // the target has confirmed its copy
		if j.State == migrate.StateFinish {
			m["Owed"] = map[string]bool{"Moved": true} // without it the job counts as one of an older version
		}
		maps.Copy(m, r.extra)
		list = append(list, m)
	}
	path := filepath.Join(t.TempDir(), "migrations.json")
	b, _ := json.Marshal(list)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := migrate.New(r.app.MoveOptions(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	r.app.Moves = m
}

// accounts switches the dashboard to multi-user mode.
func (r *moveRig) accounts(t *testing.T) *access.Store {
	t.Helper()
	if err := r.app.openAccounts(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.app.migrateOwner(); err != nil {
		t.Fatal(err)
	}
	st := r.app.store()
	t.Cleanup(func() { st.Close() })
	return st
}

func (r *moveRig) decision(id string) string { j, _ := r.app.Moves.Get(id); return j.Decision }

func toLocal(state migrate.State) migrate.Job {
	return migrate.Job{ID: "m1", Server: "surv", Name: "Survival", From: "vps", FromName: "VPS", To: "local", ToName: "Local", Port: 25570,
		State: state, WasRunning: true, Finished: time.Now()}
}

func toVPS(state migrate.State) migrate.Job {
	j := toLocal(state)
	j.From, j.FromName, j.To, j.ToName = "local", "Local", "vps", "VPS"
	return j
}

// moved is a completed move from the remote node to the default node: whoever reads a node from the request or falls
// back to the default one hits the wrong copy.
func moved(t *testing.T) *moveRig {
	return newMoveRig(t, hostWith(moveServer("surv", nil)), hostWith(moveServer("surv", oldCopy("m1", "local", "Local"))), toLocal(migrate.StateDone))
}

func trigger(rec *httptest.ResponseRecorder) string { return rec.Header().Get("HX-Trigger") }

func confirmForm(id string) url.Values { return url.Values{"confirm": {id}} }

func hx(d *moveRig, method, path string, form url.Values) *httptest.ResponseRecorder {
	if method == "POST" && form == nil {
		form = url.Values{}
	}
	return d.do(method, path, form, true)
}

// ---------------- Start ----------------

func TestMoveDialogOffersPossibleTargets(t *testing.T) {
	r := newMoveRig(t, hostWith(moveServer("surv", nil)), hostWith())
	r.vps.taken = 25565
	r.cfg.Update(func(s *config.Settings) {
		s.Nodes[0].BindIPs, s.Nodes[0].DefaultBindIP = []string{"10.0.0.9"}, "10.0.0.9"
		s.BindIPs = []string{"192.168.1.10"}
	})
	body := hx(r, "GET", "/n/local/s/surv/move", nil).Body.String()
	for _, want := range []string{`<option value="vps" selected>VPS</option>`, `value="25570"`, "Port 25565 is taken there.",
		`<option value="10.0.0.9" selected>`, `hx-post="/n/local/s/surv/move/check"`, "Players need the new address"} {
		if !strings.Contains(body, want) {
			t.Errorf("dialog lacks %q:\n%s", want, body)
		}
	}
	for _, not := range []string{`<option value="local"`, "192.168.1.10"} {
		if strings.Contains(body, not) {
			t.Errorf("dialog contains %q, which belongs to the source", not)
		}
	}
	// The check asks the target with its own addresses and shows what it says.
	r.vps.report = api.TransferReport{Errors: []string{"No room"}, Warnings: []string{"Little memory"}}
	form := url.Values{"to": {"vps"}, "port": {"25570"}, "bindIp": {"10.0.0.9"}}
	body = hx(r, "POST", "/n/local/s/surv/move/check", form).Body.String()
	if !strings.Contains(body, "No room") || !strings.Contains(body, "Little memory") || !strings.Contains(body, `id="move-go" disabled`) {
		t.Errorf("check:\n%s", body)
	}
	if c := r.vps.check; c.Bytes != 3<<30 || c.Server.Port != 25570 || c.Server.BindIP != "10.0.0.9" || !slices.Equal(c.BindIPs, []string{"10.0.0.9"}) {
		t.Errorf("the target was asked %+v", c)
	}
	r.vps.report = api.TransferReport{}
	if body = hx(r, "POST", "/n/local/s/surv/move/check", form).Body.String(); strings.Contains(body, "disabled") || !strings.Contains(body, "3.0 GB") {
		t.Errorf("a check without errors does not allow the start:\n%s", body)
	}
}

func TestMoveStartRefusesBadInput(t *testing.T) {
	r := newMoveRig(t, hostWith(moveServer("surv", nil)), hostWith())
	for name, form := range map[string]url.Values{
		"same node":    {"to": {"local"}, "port": {"25565"}},
		"unknown node": {"to": {"nope"}, "port": {"25565"}},
		"no node":      {"port": {"25565"}},
		"bad port":     {"to": {"vps"}, "port": {"25565x"}},
		"port range":   {"to": {"vps"}, "port": {"70000"}},
		"foreign ip":   {"to": {"vps"}, "port": {"25565"}, "bindIp": {"10.1.1.1"}},
	} {
		if rec := hx(r, "POST", "/n/local/s/surv/move", form); !strings.Contains(trigger(rec), `"crit"`) || len(r.app.Moves.Jobs()) != 0 {
			t.Fatalf("%s: %d %s, jobs %v", name, rec.Code, trigger(rec), r.app.Moves.Jobs())
		}
	}
}

func TestMoveStartAndCancel(t *testing.T) {
	r := newMoveRig(t, hostWith(moveServer("surv", nil)), hostWith())
	rec := hx(r, "POST", "/n/local/s/surv/move", url.Values{"to": {"vps"}, "port": {"25571"}})
	if got := rec.Header().Get("HX-Redirect"); got != "/n/local/s/surv" {
		t.Fatalf("start: %d redirect %q %s", rec.Code, got, trigger(rec))
	}
	jobs := r.app.Moves.Jobs()
	if len(jobs) != 1 || jobs[0].From != "local" || jobs[0].To != "vps" || jobs[0].Port != 25571 || jobs[0].ToName != "VPS" {
		t.Fatalf("jobs %+v", jobs)
	}
	if rec := hx(r, "POST", "/n/local/s/surv/move", url.Values{"to": {"vps"}, "port": {"25571"}}); !strings.Contains(trigger(rec), "already moving") {
		t.Errorf("second start: %s", trigger(rec))
	}
	if body := hx(r, "GET", "/migrations", nil).Body.String(); !strings.Contains(body, "Survival is moving") || !strings.Contains(body, "/cancel") {
		t.Errorf("a running move is not shown:\n%s", body)
	}
	if rec := hx(r, "POST", "/migrations/"+jobs[0].ID+"/cancel", nil); rec.Code != http.StatusNoContent || !strings.Contains(trigger(rec), "moves-changed") {
		t.Errorf("cancel: %d %s", rec.Code, trigger(rec))
	}
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if j, _ := r.app.Moves.Get(jobs[0].ID); j.State == migrate.StateCancelled {
			break
		} else if time.Now().After(end) {
			t.Fatalf("not cancelled: %+v", j)
		}
	}
	if body := hx(r, "GET", "/migrations", nil).Body.String(); !strings.Contains(body, "The move of Survival to VPS was cancelled") || strings.Contains(body, "every ") {
		t.Errorf("after the cancel:\n%s", body)
	}
}

// An agent from before this feature drops the lock, so it can be neither target nor source.
func TestMoveNeedsTransferOnBothSides(t *testing.T) {
	r := newMoveRig(t, hostWith(moveServer("surv", nil)), hostWith(moveServer("far", nil)))
	inner := r.agent.Handler
	r.agent.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/v1/info" {
			inner.ServeHTTP(w, req)
			return
		}
		rec := httptest.NewRecorder()
		inner.ServeHTTP(rec, req)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(strings.Replace(rec.Body.String(), `"Transfer":true`, `"Transfer":false`, 1)))
	})
	r.reg.Refresh(context.Background(), false, 0)
	if body := hx(r, "GET", "/n/local/s/surv/move", nil).Body.String(); strings.Contains(body, `<option value="vps"`) || !strings.Contains(body, "no possible target") {
		t.Errorf("an outdated agent is offered:\n%s", body)
	}
	if hx(r, "POST", "/n/local/s/surv/move", url.Values{"to": {"vps"}, "port": {"25565"}}); len(r.app.Moves.Jobs()) != 0 {
		t.Error("moved to an outdated agent")
	}
	if body := hx(r, "GET", "/n/vps/s/far/move", nil).Body.String(); !strings.Contains(body, "VPS cannot move servers yet") {
		t.Errorf("an outdated source:\n%s", body)
	}
	if hx(r, "POST", "/n/vps/s/far/move", url.Values{"to": {"local"}, "port": {"25565"}}); len(r.app.Moves.Jobs()) != 0 {
		t.Error("moved from an outdated agent")
	}
}

func TestMoveRights(t *testing.T) {
	r := newMoveRig(t, hostWith(moveServer("surv", nil)), hostWith())
	st := r.accounts(t)
	node := func(n string) access.Scope { return access.Scope{Level: access.LevelNode, Node: n} }
	src := addUser(t, st, "src")
	giveRole(t, st, src, access.RoleAdmin, node("local")) // may delete on the source, not create on the target
	dst := addUser(t, st, "dst")
	giveRole(t, st, dst, access.RoleAdmin, node("vps"))
	giveRole(t, st, dst, access.RoleOperator, node("local")) // sees the server but may not delete it
	form := url.Values{"to": {"vps"}, "port": {"25565"}}

	c := r.cookieFor(t, st, "src")
	if body := r.as(c, "GET", "/n/local/s/surv/move", nil, true).Body.String(); strings.Contains(body, "vps") || strings.Contains(body, "VPS") {
		t.Errorf("a target without the right to create is offered:\n%s", body)
	}
	if rec := r.as(c, "POST", "/n/local/s/surv/move", form, true); len(r.app.Moves.Jobs()) != 0 {
		t.Errorf("moved without the right to create: %d", rec.Code)
	}
	if body := r.as(c, "GET", "/n/local/s/surv", nil, false).Body.String(); strings.Contains(body, "/surv/move") {
		t.Error("the button is shown although no target is possible")
	}
	c = r.cookieFor(t, st, "dst")
	if rec := r.as(c, "POST", "/n/local/s/surv/move", form, true); len(r.app.Moves.Jobs()) != 0 || rec.Code == http.StatusOK && trigger(rec) == "" {
		t.Errorf("moved without the right to delete: %d", rec.Code)
	}
	giveRole(t, st, src, access.RoleAdmin, node("vps"))
	c = r.cookieFor(t, st, "src")
	if body := r.as(c, "GET", "/n/local/s/surv", nil, false).Body.String(); !strings.Contains(body, "/surv/move") {
		t.Error("the button is missing with both rights")
	}
	r.as(c, "POST", "/n/local/s/surv/move", form, true)
	if jobs := r.app.Moves.Jobs(); len(jobs) != 1 || jobs[0].Actor != "src" || jobs[0].ActorID != src.ID {
		t.Errorf("jobs %+v", jobs)
	}
	// Someone who sees neither side learns nothing about the move.
	addUser(t, st, "none")
	if body := r.as(r.cookieFor(t, st, "none"), "GET", "/migrations", nil, true).Body.String(); strings.Contains(body, "Survival") || strings.Contains(body, "every ") {
		t.Errorf("a stranger sees the move:\n%s", body)
	}
}

// ---------------- Decisions ----------------

func TestMoveDeleteTouchesOnlyTheSource(t *testing.T) {
	r := moved(t)
	for _, form := range []url.Values{{}, confirmForm("Survival"), confirmForm("")} {
		if hx(r, "POST", "/migrations/m1/delete", form); len(r.vps.log()) != 0 {
			t.Fatalf("deleted with %v", form)
		}
	}
	// A node in the request changes nothing.
	rec := hx(r, "POST", "/migrations/m1/delete?node=local", confirmForm("surv"))
	if rec.Code != http.StatusNoContent || !strings.Contains(trigger(rec), "moves-changed") {
		t.Fatalf("delete: %d %s", rec.Code, trigger(rec))
	}
	if got := r.vps.log(); !slices.Equal(got, []string{"delete surv m1"}) {
		t.Errorf("source: %v", got)
	}
	if got := r.local.log(); len(got) != 0 {
		t.Errorf("the target was touched: %v", got)
	}
	if r.decision("m1") != migrate.DecisionDeleted {
		t.Errorf("decision %q", r.decision("m1"))
	}
	if rec := hx(r, "POST", "/migrations/m1/delete", confirmForm("surv")); !strings.Contains(trigger(rec), `"crit"`) || len(r.vps.log()) != 1 {
		t.Errorf("second delete: %s %v", trigger(rec), r.vps.log())
	}
	if rec := hx(r, "GET", "/migrations/m1", nil); rec.Code != http.StatusNoContent || !strings.Contains(trigger(rec), "moves-changed") {
		t.Errorf("the question is asked again: %d %s", rec.Code, rec.Body)
	}
}

func TestMoveDeleteLeavesThePageOfTheOldCopy(t *testing.T) {
	r := moved(t)
	req := httptest.NewRequest("POST", "/migrations/m1/delete", strings.NewReader(confirmForm("surv").Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	req.Header.Set("HX-Current-URL", "http://example.com/n/vps/s/surv?tab=files")
	req.Header.Set("Origin", "http://example.com")
	req.Host = "example.com"
	req.AddCookie(r.cookie)
	rec := httptest.NewRecorder()
	r.h.ServeHTTP(rec, req)
	if got := rec.Header().Get("HX-Redirect"); got != "/n/local/s/surv" {
		t.Errorf("redirect %q", got)
	}
}

func TestMoveDeleteNeedsTheServerOnTheTarget(t *testing.T) {
	r := moved(t)
	r.local.servers = map[string]*server.Server{}
	if rec := hx(r, "POST", "/migrations/m1/delete", confirmForm("surv")); !strings.Contains(trigger(rec), "old copy is kept") || len(r.vps.log()) != 0 {
		t.Errorf("%s %v", trigger(rec), r.vps.log())
	}
	if body := hx(r, "GET", "/migrations/m1", nil).Body.String(); strings.Contains(body, "/delete") || !strings.Contains(body, "may be the only one") {
		t.Errorf("the dialog offers to delete the last copy:\n%s", body)
	}
}

func TestMoveKeep(t *testing.T) {
	r := moved(t)
	body := hx(r, "GET", "/migrations/m1", nil).Body.String()
	for _, want := range []string{`data-move-dialog="m1"`, "/migrations/m1/keep", "/migrations/m1/delete", "{&#34;confirm&#34;:&#34;surv&#34;}", `data-dlg-tone="danger"`, "Running"} {
		if !strings.Contains(body, want) {
			t.Errorf("question lacks %q:\n%s", want, body)
		}
	}
	hx(r, "POST", "/migrations/m1/keep", nil)
	if r.decision("m1") != migrate.DecisionKeep || len(r.vps.log())+len(r.local.log()) != 0 {
		t.Errorf("decision %q, calls %v %v", r.decision("m1"), r.vps.log(), r.local.log())
	}
	if body := hx(r, "GET", "/migrations", nil).Body.String(); strings.Contains(body, "Survival") || strings.Contains(body, "every ") {
		t.Errorf("still asking:\n%s", body)
	}
	// The kept copy stays recognisable and can be deleted on its page.
	if body := hx(r, "GET", "/n/vps/s/surv", nil).Body.String(); !strings.Contains(body, "/migrations/m1/delete") || !strings.Contains(body, "/migrations/m1/release") || strings.Contains(body, "/uninstall") {
		t.Errorf("page of the old copy:\n%s", body)
	}
	hx(r, "POST", "/migrations/m1/delete", confirmForm("surv"))
	if r.decision("m1") != migrate.DecisionDeleted {
		t.Error("a kept copy cannot be deleted")
	}
}

func TestMoveRelease(t *testing.T) {
	r := moved(t)
	if hx(r, "POST", "/migrations/m1/release", confirmForm("")); r.decision("m1") != "" {
		t.Fatal("released without confirmation")
	}
	// The server exists on the target: nothing to confirm, and nothing happens.
	if body := hx(r, "GET", "/migrations/m1/release", nil).Body.String(); strings.Contains(body, "<form") {
		t.Errorf("offered while the server exists on the target:\n%s", body)
	}
	if hx(r, "POST", "/migrations/m1/release", confirmForm("surv")); len(r.vps.log()) != 0 {
		t.Fatal("released although the server exists on the target")
	}
	// force does not help as long as the target answers.
	if hx(r, "POST", "/migrations/m1/release", url.Values{"confirm": {"surv"}, "force": {"server"}}); len(r.vps.log()) != 0 {
		t.Fatal("force overrides the answer of the target")
	}
	r.local.servers = map[string]*server.Server{}
	body := hx(r, "GET", "/migrations/m1/release", nil).Body.String()
	if !strings.Contains(body, `data-confirm="surv"`) || strings.Contains(body, `name="force"`) {
		t.Errorf("dialog without the server on the target:\n%s", body)
	}
	hx(r, "POST", "/migrations/m1/release", confirmForm("surv"))
	if got := r.vps.log(); r.decision("m1") != migrate.DecisionReleased || !slices.Equal(got, []string{"unlock surv m1"}) || len(r.local.log()) != 0 {
		t.Errorf("decision %q, source %v, target %v", r.decision("m1"), got, r.local.log())
	}
}

func TestMoveReleaseWarnsWhenTheTargetIsGone(t *testing.T) {
	r := newMoveRig(t, hostWith(moveServer("surv", oldCopy("m1", "vps", "VPS"))), hostWith(moveServer("surv", nil)), toVPS(migrate.StateDone))
	r.agent.Close()
	// Confirmed in a dialog that knew nothing of the risk: the answer is the dialog with the warning.
	rec := hx(r, "POST", "/migrations/m1/release", confirmForm("surv"))
	body := rec.Body.String()
	if len(r.local.log()) != 0 || !strings.Contains(body, `name="force" value="target"`) || !strings.Contains(body, "Two copies could run") || !strings.Contains(body, "rejected token or certificate") {
		t.Fatalf("%d %s %v\n%s", rec.Code, trigger(rec), r.local.log(), body)
	}
	if hx(r, "POST", "/migrations/m1/release", url.Values{"confirm": {"no"}, "force": {"target"}}); len(r.local.log()) != 0 {
		t.Fatal("forced without confirmation")
	}
	hx(r, "POST", "/migrations/m1/release", url.Values{"confirm": {"surv"}, "force": {"target"}})
	if got := r.local.log(); !slices.Equal(got, []string{"unlock surv m1"}) || r.decision("m1") != migrate.DecisionReleased {
		t.Errorf("%v %q", got, r.decision("m1"))
	}
}

func TestMoveDecisionRights(t *testing.T) {
	r := moved(t)
	st := r.accounts(t)
	onServer := func(n string) access.Scope { return access.Scope{Level: access.LevelServer, Node: n, Server: "surv"} }
	giveRole(t, st, addUser(t, st, "owner"), access.RoleAdmin, onServer("local")) // the grant has moved to the target
	giveRole(t, st, addUser(t, st, "viewer"), access.RoleViewer, onServer("local"))
	addUser(t, st, "none")

	for _, name := range []string{"viewer", "none"} {
		c := r.cookieFor(t, st, name)
		for _, p := range []string{"", "/release"} {
			if rec := r.as(c, "GET", "/migrations/m1"+p, nil, true); rec.Code != http.StatusNotFound {
				t.Errorf("%s GET %q: %d", name, p, rec.Code)
			}
		}
		for _, p := range []string{"cancel", "keep", "delete", "release"} {
			if rec := r.as(c, "POST", "/migrations/m1/"+p, confirmForm("surv"), true); rec.Code != http.StatusNotFound {
				t.Errorf("%s %s: %d", name, p, rec.Code)
			}
		}
	}
	if r.decision("m1") != "" || len(r.vps.log()) != 0 {
		t.Fatal("somebody without the right has decided")
	}
	// The viewer learns the new address but is not asked and does not poll.
	body := r.as(r.cookieFor(t, st, "viewer"), "GET", "/migrations", nil, true).Body.String()
	if !strings.Contains(body, "data-move-news") || strings.Contains(body, "data-move-ask") || strings.Contains(body, "every ") {
		t.Errorf("viewer:\n%s", body)
	}
	c := r.cookieFor(t, st, "owner")
	if body := r.as(c, "GET", "/migrations", nil, true).Body.String(); !strings.Contains(body, `data-move-ask="m1"`) {
		t.Errorf("a user with only the server is not asked:\n%s", body)
	}
	if r.as(c, "POST", "/migrations/m1/delete", confirmForm("surv"), true); r.decision("m1") != migrate.DecisionDeleted {
		t.Error("a user with only the server cannot decide")
	}
	entries, _, err := st.Audit(access.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, e := range entries {
		found = found || e.Action == "server.move.delete" && e.Outcome == access.OK && e.Actor == "owner" && e.Node == "vps" && e.Server == "surv"
	}
	if !found {
		t.Errorf("the decision is not in the audit log: %+v", entries)
	}
}

// ---------------- Display ----------------

func TestMovesPollOnlyWhileSomethingIsOpen(t *testing.T) {
	r := newMoveRig(t, hostWith(moveServer("surv", nil)), hostWith())
	for _, c := range []struct {
		state    migrate.State
		decision string
		want     string
	}{
		{migrate.StateCopy, "", "every 3s"}, {migrate.StateRollback, "", "every 3s"}, {migrate.StateDone, "", "every 20s"},
		{migrate.StateDone, migrate.DecisionKeep, ""}, {migrate.StateFailed, "", ""}, {migrate.StateCancelled, "", ""},
	} {
		j := toVPS(c.state)
		j.Decision = c.decision
		r.seed(t, j)
		for _, page := range []string{"/", "/settings", "/nodes", "/migrations"} { // every page of the layout
			body := r.do("GET", page, nil, page == "/migrations").Body.String()
			_, tag, ok := strings.Cut(body, `id="moves"`)
			tag, _, _ = strings.Cut(tag, ">")
			if !ok || !strings.Contains(tag, "moves-refresh from:body") || strings.Contains(tag, "every ") != (c.want != "") || !strings.Contains(tag, c.want) {
				t.Errorf("%s %q on %s: %s", c.state, c.decision, page, tag)
			}
		}
	}
}

func TestOldCopyIsRecognisable(t *testing.T) {
	r := moved(t)
	body := r.do("GET", "/", nil, false).Body.String()
	for _, want := range []string{"→ <a href=\"/n/local/s/surv\">Local</a>", "Moved → Local"} {
		if !strings.Contains(body, want) {
			t.Errorf("overview or sidebar lack %q", want)
		}
	}
	if strings.Contains(body, "/n/vps/s/surv/action/start") {
		t.Error("the old copy can be started from the overview")
	}
	// Changing it is refused in the language of the interface.
	if rec := hx(r, "GET", "/n/vps/s/surv/move", nil); !strings.Contains(trigger(rec), "This server is moving to another node") {
		t.Errorf("%s", trigger(rec))
	}
	if rec := hx(r, "POST", "/n/vps/s/surv/files/delete", url.Values{"path": {"ops.json"}}); !strings.Contains(trigger(rec), "Delete failed: This server is moving") {
		t.Errorf("files: %d %s", rec.Code, trigger(rec))
	}
}

func TestMovingNodeCannotBeRemoved(t *testing.T) {
	r := newMoveRig(t, hostWith(moveServer("surv", nil)), hostWith(), toVPS(migrate.StateCopy))
	if rec := hx(r, "POST", "/nodes/vps/remove", confirmForm("VPS")); !strings.Contains(trigger(rec), "moving from or to VPS") || len(r.cfg.Get().Nodes) != 1 {
		t.Errorf("%d %s, nodes %v", rec.Code, trigger(rec), r.cfg.Get().Nodes)
	}
	if rec := hx(r, "GET", "/nodes/vps/remove", nil); !strings.Contains(trigger(rec), "moving from or to VPS") {
		t.Errorf("dialog: %d %s", rec.Code, trigger(rec))
	}
}

// Every state renders on every place it is shown, in both languages, with its texts translated.
func TestMoveTemplates(t *testing.T) {
	states := []migrate.State{migrate.StatePrepare, migrate.StateLock, migrate.StateCopy, migrate.StateVerify, migrate.StateCommit, migrate.StateStart,
		migrate.StateFinish, migrate.StateRollback, migrate.StateDone, migrate.StateFailed, migrate.StateCancelled}
	r := newMoveRig(t, hostWith(), hostWith(moveServer("surv", nil)))
	for _, l := range i18n.Languages {
		r.cfg.Update(func(s *config.Settings) { s.Language = l.Code })
		for _, state := range states {
			for _, note := range []string{"", migrate.ErrTargetUnreachable.Error() + ": x <b>y</b>"} {
				j := toVPS(state)
				j.Total, j.Copied, j.ExternalData = 4<<30, 1<<30, "/mnt/world"
				if j.Active() {
					j.Waiting = note
				} else {
					j.Error = note
				}
				phase := server.MoveMoving
				if state == migrate.StateDone {
					phase = server.MoveMoved
				}
				lock := &server.Move{ID: "m1", Phase: phase, To: "vps", ToName: "VPS"}
				if state == migrate.StateFailed || state == migrate.StateCancelled {
					lock = nil
				}
				r.seed(t, j)
				r.local.mu.Lock()
				r.local.servers = map[string]*server.Server{"surv": moveServer("surv", lock)}
				r.local.mu.Unlock()
				paths := []string{"/", "/n/local/s/surv", "/migrations", "/migrations/m1", "/migrations/m1/release"}
				if lock == nil {
					paths = append(paths, "/n/local/s/surv/move")
				}
				for _, p := range paths {
					rec := r.do("GET", p, nil, p != "/")
					body := rec.Body.String()
					if rec.Code != http.StatusOK && rec.Code != http.StatusNoContent || strings.Contains(body, "%!") || strings.Contains(body, "<b>y</b>") || strings.Contains(body, "ZgotmplZ") {
						t.Errorf("%s %s %s: %d\n%s", l.Code, state, p, rec.Code, body)
					}
					if p == "/migrations" && note != "" {
						if want := i18n.T(l.Code, migrate.ErrTargetUnreachable.Error()); !strings.Contains(body, want) {
							t.Errorf("%s %s: the reason %q is missing:\n%s", l.Code, state, want, body)
						}
					}
				}
			}
		}
	}
}

// ---------------- Wiring ----------------

func TestMoveOptions(t *testing.T) {
	r := newMoveRig(t, hostWith(moveServer("surv", nil)), hostWith())
	o := r.app.MoveOptions("x")
	if err := o.MoveGrants("local", "vps", "surv"); err != nil {
		t.Errorf("single-user mode: %v", err)
	}
	o.Audit(toVPS(migrate.StateDone), "server.move.finish", access.OK) // must not panic without accounts
	if _, ok := o.Node("nope"); ok {
		t.Error("an unknown node exists")
	}
	// Accounts switched on later are used by the same options.
	st := r.accounts(t)
	u := addUser(t, st, "u")
	giveRole(t, st, u, access.RoleAdmin, access.Scope{Level: access.LevelServer, Node: "local", Server: "surv"})
	if err := o.MoveGrants("local", "vps", "surv"); err != nil {
		t.Fatal(err)
	}
	if p := principal(t, st, u); !p.Can(access.ServerDelete, "vps", "surv") || p.Can(access.ServerDelete, "local", "surv") {
		t.Error("the grant did not move")
	}
	j := toVPS(migrate.StateDone)
	j.ActorID, j.Actor = u.ID, "u"
	o.Audit(j, "server.move.finish", access.OK)
	o.Audit(toVPS(migrate.StateFailed), "server.move.finish", access.Fail) // began in single-user mode
	entries, _, _ := st.Audit(access.Filter{})
	if !slices.ContainsFunc(entries, func(e access.Entry) bool { return e.Action == "server.move.finish" && e.Actor == "system" }) {
		t.Errorf("no actor: %+v", entries)
	}
	if !slices.ContainsFunc(entries, func(e access.Entry) bool {
		return e.Action == "server.move.finish" && e.Actor == "u" && e.Node == "vps"
	}) {
		t.Errorf("audit: %+v", entries)
	}
	bad := filepath.Join(t.TempDir(), "migrations.json")
	if err := os.WriteFile(bad, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := migrate.New(r.app.MoveOptions(bad)); err == nil {
		t.Error("a broken migrations.json is ignored")
	}
}

// ---------------- Moves that ended badly ----------------

// lostSource is a rollback that has cleared the target and waits for the source, which is gone.
func lostSource(t *testing.T) *moveRig {
	t.Helper()
	r := newMoveRig(t, hostWith(), hostWith(moveServer("surv", &server.Move{ID: "m1", Phase: server.MoveMoving, To: "local", ToName: "Local"})))
	r.agent.Close()
	r.extra = map[string]any{"Undo": migrate.StateCopy, "Locked": true}
	r.seed(t, toLocal(migrate.StateRollback))
	r.app.Moves.Resume()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if j, _ := r.app.Moves.Get("m1"); j.ForceRelease {
			return r
		} else if time.Now().After(end) {
			t.Fatalf("the source does not count as lost: %+v", j)
		}
	}
}

func forced(reason string) url.Values { return url.Values{"confirm": {"surv"}, "force": {reason}} }

func TestMoveReleaseWithoutTheSource(t *testing.T) {
	r := lostSource(t)
	if body := hx(r, "GET", "/migrations", nil).Body.String(); !strings.Contains(body, "/migrations/m1/release") {
		t.Fatalf("no way out offered:\n%s", body)
	}
	for _, rec := range []*httptest.ResponseRecorder{
		hx(r, "GET", "/migrations/m1/release", nil),
		hx(r, "POST", "/migrations/m1/release", confirmForm("surv")),
		hx(r, "POST", "/migrations/m1/release", forced("target")), // another risk than the real one was confirmed
	} {
		body := rec.Body.String()
		if !strings.Contains(body, `name="force" value="source"`) || !strings.Contains(body, "Cubeherd cannot reach VPS") || strings.Contains(body, "wo copies could run") {
			t.Fatalf("dialog: %s\n%s", trigger(rec), body)
		}
	}
	rec := hx(r, "POST", "/migrations/m1/release", forced("source"))
	if !strings.Contains(trigger(rec), "unlocked as soon as VPS is reachable again") || strings.Contains(trigger(rec), "can be used again") {
		t.Errorf("%d %s", rec.Code, trigger(rec))
	}
	if j, _ := r.app.Moves.Get("m1"); j.State != migrate.StateFailed || !j.SourceLocked {
		t.Errorf("%+v", j)
	}
	// The original is still locked: nothing may claim something else, and the way out stays.
	body := hx(r, "GET", "/migrations", nil).Body.String()
	if strings.Contains(body, "is unlocked again") || !strings.Contains(body, "The original on VPS is still locked.") || !strings.Contains(body, "/migrations/m1/release") {
		t.Errorf("banner:\n%s", body)
	}
}

func TestLockedOriginalOfAnEndedMove(t *testing.T) {
	for _, superseded := range []bool{false, true} {
		lock := &server.Move{ID: "m1", Phase: server.MoveMoving, To: "vps", ToName: "VPS"}
		r := newMoveRig(t, hostWith(moveServer("surv", lock)), hostWith())
		r.extra = map[string]any{"Owed": map[string]bool{"Unlock": true}}
		force, other := "locked", "superseded"
		if superseded {
			r.extra["Superseded"], force, other = "m2", other, force
		}
		j := toVPS(migrate.StateFailed)
		j.Decision = migrate.DecisionReleased
		r.seed(t, j)
		if body := hx(r, "GET", "/migrations", nil).Body.String(); strings.Contains(body, "is unlocked again") || !strings.Contains(body, "still locked") {
			t.Errorf("banner:\n%s", body)
		}
		body := hx(r, "GET", "/n/local/s/surv", nil).Body.String()
		if strings.Contains(body, "is moving to") || !strings.Contains(body, "This server is still locked") || !strings.Contains(body, "/migrations/m1/release") ||
			strings.Contains(body, "is on another node by now") != superseded {
			t.Errorf("superseded %v, page:\n%s", superseded, body)
		}
		if body := r.do("GET", "/", nil, false).Body.String(); strings.Contains(body, "→ VPS") || strings.Contains(body, ">Moving<") {
			t.Errorf("the overview says that it is moving")
		}
		body = hx(r, "GET", "/migrations/m1/release", nil).Body.String()
		if !strings.Contains(body, `name="force" value="`+force+`"`) || !strings.Contains(body, "Two copies could run") || strings.Contains(body, "is on another node by now") != superseded {
			t.Errorf("superseded %v, dialog:\n%s", superseded, body)
		}
		if hx(r, "POST", "/migrations/m1/release", confirmForm("surv")); len(r.local.log()) != 0 {
			t.Fatal("unlocked without the warning")
		}
		if hx(r, "POST", "/migrations/m1/release", forced(other)); len(r.local.log()) != 0 {
			t.Fatal("unlocked although another warning was confirmed")
		}
		rec := hx(r, "POST", "/migrations/m1/release", forced(force))
		if got := r.local.log(); !slices.Equal(got, []string{"unlock surv m1"}) || !strings.Contains(trigger(rec), "can be used again") {
			t.Errorf("%v %s", got, trigger(rec))
		}
	}
}

func TestMoveReleaseThatHasBegun(t *testing.T) {
	r := moved(t)
	r.extra = map[string]any{"Releasing": true}
	r.seed(t, toLocal(migrate.StateDone))
	if body := hx(r, "GET", "/migrations", nil).Body.String(); !strings.Contains(body, "/migrations/m1/release") {
		t.Errorf("not offered:\n%s", body)
	}
	for _, rec := range []*httptest.ResponseRecorder{hx(r, "GET", "/migrations/m1/release", nil), hx(r, "POST", "/migrations/m1/release", confirmForm("surv"))} {
		if body := rec.Body.String(); !strings.Contains(body, `name="force" value="server"`) || !strings.Contains(body, "Two copies could run") || len(r.vps.log()) != 0 {
			t.Fatalf("%s %v\n%s", trigger(rec), r.vps.log(), body)
		}
	}
	if hx(r, "POST", "/migrations/m1/release", forced("server")); r.decision("m1") != migrate.DecisionReleased || !slices.Equal(r.vps.log(), []string{"unlock surv m1"}) {
		t.Errorf("%q %v", r.decision("m1"), r.vps.log())
	}
}

// ---------------- What a user with rights on just one server learns ----------------

// Uninstalling a server leaves its grants behind. They must not count for another server that is on its way there.
func TestOldGrantOnTheTargetDoesNotCount(t *testing.T) {
	for _, c := range []struct {
		state, undo migrate.State
		counts      bool
	}{
		{migrate.StateCopy, "", false}, {migrate.StateVerify, "", false}, {migrate.StateRollback, migrate.StateCopy, false},
		{migrate.StateFailed, migrate.StateCopy, false}, {migrate.StateCancelled, migrate.StateLock, false},
		{migrate.StateCommit, "", true}, {migrate.StateRollback, migrate.StateStart, true}, {migrate.StateDone, "", true},
	} {
		r := newMoveRig(t, hostWith(moveServer("surv", nil)), hostWith())
		r.extra = map[string]any{"Undo": c.undo}
		r.seed(t, toVPS(c.state))
		st := r.accounts(t)
		giveRole(t, st, addUser(t, st, "old"), access.RoleAdmin, access.Scope{Level: access.LevelServer, Node: "vps", Server: "surv"})
		giveRole(t, st, addUser(t, st, "node"), access.RoleAdmin, access.Scope{Level: access.LevelNode, Node: "vps"})
		old, node := r.cookieFor(t, st, "old"), r.cookieFor(t, st, "node")
		if got := strings.Contains(r.as(old, "GET", "/migrations", nil, true).Body.String(), "Survival"); got != c.counts {
			t.Errorf("%s/%s: sees the move = %v", c.state, c.undo, got)
		}
		if !strings.Contains(r.as(node, "GET", "/migrations", nil, true).Body.String(), "Survival") {
			t.Errorf("%s/%s: an admin of the target does not see the move", c.state, c.undo)
		}
		if got := r.as(old, "POST", "/migrations/m1/cancel", url.Values{}, true).Code != http.StatusNotFound; got != c.counts {
			t.Errorf("%s/%s: may decide = %v", c.state, c.undo, got)
		}
	}
}

func TestMoveDetailsNeedRightsOnTheNodes(t *testing.T) {
	const raw = `Post "https://10.0.0.3:8421/v1": dial tcp 10.0.0.3:8421: connect: connection refused`
	onServer := access.Scope{Level: access.LevelServer, Node: "local", Server: "surv"}
	for _, state := range []migrate.State{migrate.StateCopy, migrate.StateDone, migrate.StateFailed} {
		j := toVPS(state)
		j.Error, j.Waiting = migrate.ErrTargetUnreachable.Error()+": "+raw+"\nsecond line 10.0.0.3", migrate.ErrTargetUnreachable.Error()+": "+raw
		r := newMoveRig(t, hostWith(moveServer("surv", nil)), hostWith(), j)
		st := r.accounts(t)
		for name, role := range map[string]string{"viewer": access.RoleViewer, "customer": access.RoleAdmin} {
			u := addUser(t, st, name)
			giveRole(t, st, u, role, onServer)
			giveRole(t, st, u, role, access.Scope{Level: access.LevelServer, Node: "vps", Server: "surv"})
		}
		giveRole(t, st, addUser(t, st, "admin2"), access.RoleAdmin, access.Scope{Level: access.LevelGlobal})
		paths := []string{"/migrations", "/migrations/m1", "/migrations/m1/release"}
		for _, name := range []string{"viewer", "customer", "admin2"} {
			c, seen := r.cookieFor(t, st, name), false
			for _, p := range paths {
				body := r.as(c, "GET", p, nil, true).Body.String()
				seen = seen || strings.Contains(body, "10.0.0.3")
				if p == "/migrations" && !strings.Contains(body, "The target node is unreachable") {
					t.Errorf("%s %s: no reason at all:\n%s", state, name, body)
				}
			}
			if seen != (name == "admin2") {
				t.Errorf("%s: %s sees the address = %v", state, name, seen)
			}
		}
	}
	// The same for the answer to a decision: the target is gone, its address is in the error.
	r := newMoveRig(t, hostWith(moveServer("surv", oldCopy("m1", "vps", "VPS"))), hostWith(), toVPS(migrate.StateDone))
	r.agent.Close()
	st := r.accounts(t)
	giveRole(t, st, addUser(t, st, "customer"), access.RoleAdmin, access.Scope{Level: access.LevelServer, Node: "vps", Server: "surv"})
	rec := r.as(r.cookieFor(t, st, "customer"), "POST", "/migrations/m1/delete", confirmForm("surv"), true)
	if !strings.Contains(trigger(rec), "The target node is unreachable") || strings.Contains(trigger(rec), "127.0.0.1") {
		t.Errorf("%s", trigger(rec))
	}
	if body := r.as(r.cookieFor(t, st, "customer"), "GET", "/migrations/m1", nil, true).Body.String(); strings.Contains(body, "127.0.0.1") {
		t.Errorf("dialog:\n%s", body)
	}
}

// app.js only counts a move as asked about when the question itself was closed.
func TestOnlyTheQuestionCountsAsAsked(t *testing.T) {
	r := moved(t)
	if body := hx(r, "GET", "/migrations/m1", nil).Body.String(); !strings.Contains(body, `data-move-question="m1"`) {
		t.Error("the question is not marked")
	}
	if body := hx(r, "GET", "/migrations/m1/release", nil).Body.String(); strings.Contains(body, "data-move-question") || !strings.Contains(body, `data-move-dialog="m1"`) {
		t.Error("the release dialog counts as the question")
	}
	js, _ := staticFS.ReadFile("static/app.js")
	if !strings.Contains(string(js), "MOVE_ASKED, q.dataset.moveQuestion") || strings.Contains(string(js), "dataset.moveDialog") {
		t.Error("app.js uses another mark")
	}
}

func TestFinishIsOfferedOnlyWithoutTheSource(t *testing.T) {
	finish := func(r *moveRig) bool {
		return strings.Contains(hx(r, "GET", "/migrations", nil).Body.String(), "/migrations/m1/keep")
	}
	j := toLocal(migrate.StateFinish)
	j.Waiting = "x"
	r := newMoveRig(t, hostWith(moveServer("surv", nil)), hostWith(), j)
	if finish(r) {
		t.Error("offered although the source may be fine")
	}
	r.agent.Close()
	r.app.Moves.Resume()
	for end := time.Now().Add(5 * time.Second); !finish(r); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("not offered although only the source is missing")
		}
	}
	if hx(r, "POST", "/migrations/m1/keep", nil); r.decision("m1") != migrate.DecisionKeep {
		t.Error("and it does not work")
	}
}

func TestLinkToTheNewPlaceNeedsTheRightToSeeIt(t *testing.T) {
	r := moved(t)
	st := r.accounts(t)
	giveRole(t, st, addUser(t, st, "src"), access.RoleViewer, access.Scope{Level: access.LevelNode, Node: "vps"})
	c := r.cookieFor(t, st, "src")
	for _, p := range []string{"/", "/n/vps/s/surv"} {
		if body := r.as(c, "GET", p, nil, false).Body.String(); strings.Contains(body, "/n/local/s/surv") || !strings.Contains(body, "Local") {
			t.Errorf("%s links to a page the user cannot open", p)
		}
	}
}

// ---------------- Another server has taken the place of the moved one ----------------

func replaced(t *testing.T) *moveRig {
	t.Helper()
	other := moveServer("surv", nil)
	other.CreatedAt, other.Port = time.Now(), 25999
	j := toLocal(migrate.StateDone)
	j.Born = other.CreatedAt.Add(-time.Hour)
	return newMoveRig(t, hostWith(other), hostWith(moveServer("surv", oldCopy("m1", "local", "Local"))), j)
}

func TestReplacedServerIsNotShownAsTheMovedOne(t *testing.T) {
	r := replaced(t)
	body := hx(r, "GET", "/migrations/m1", nil).Body.String()
	if strings.Contains(body, "/delete") || strings.Contains(body, "25999") || strings.Contains(body, "/n/local/s/surv") ||
		!strings.Contains(body, "another server with the same name on Local") || !strings.Contains(body, "/keep") {
		t.Errorf("question:\n%s", body)
	}
	if rec := hx(r, "POST", "/migrations/m1/delete", confirmForm("surv")); !strings.Contains(trigger(rec), "another server with the same name") || len(r.vps.log()) != 0 {
		t.Errorf("%s %v", trigger(rec), r.vps.log())
	}
	for _, rec := range []*httptest.ResponseRecorder{hx(r, "GET", "/migrations/m1/release", nil),
		hx(r, "POST", "/migrations/m1/release", confirmForm("surv")), hx(r, "POST", "/migrations/m1/release", forced("target"))} {
		body := rec.Body.String()
		if !strings.Contains(body, `name="force" value="replaced"`) || !strings.Contains(body, "Two copies could run") ||
			!strings.Contains(body, "may be the only copy") || strings.Contains(body, "apply there again") || len(r.vps.log()) != 0 {
			t.Fatalf("%s %v\n%s", trigger(rec), r.vps.log(), body)
		}
	}
	if hx(r, "POST", "/migrations/m1/release", forced("replaced")); r.decision("m1") != migrate.DecisionReleased || !slices.Equal(r.vps.log(), []string{"unlock surv m1"}) {
		t.Errorf("%q %v", r.decision("m1"), r.vps.log())
	}
	if len(r.local.log()) != 0 {
		t.Errorf("the other server was touched: %v", r.local.log())
	}
}

func TestGrantOnTheReplacingServerDoesNotDecide(t *testing.T) {
	r := replaced(t)
	st := r.accounts(t)
	giveRole(t, st, addUser(t, st, "other"), access.RoleAdmin, access.Scope{Level: access.LevelServer, Node: "local", Server: "surv"})
	giveRole(t, st, addUser(t, st, "node"), access.RoleAdmin, access.Scope{Level: access.LevelNode, Node: "local"})
	other, node := r.cookieFor(t, st, "other"), r.cookieFor(t, st, "node")
	for _, p := range []string{"", "/release"} {
		if rec := r.as(other, "GET", "/migrations/m1"+p, nil, true); rec.Code != http.StatusNotFound {
			t.Errorf("GET %q: %d", p, rec.Code)
		}
		if rec := r.as(node, "GET", "/migrations/m1"+p, nil, true); rec.Code != http.StatusOK {
			t.Errorf("an admin of the target, GET %q: %d", p, rec.Code)
		}
	}
	for _, p := range []string{"keep", "delete", "release"} {
		if rec := r.as(other, "POST", "/migrations/m1/"+p, url.Values{"confirm": {"surv"}, "force": {"replaced"}}, true); rec.Code != http.StatusNotFound {
			t.Errorf("%s: %d", p, rec.Code)
		}
	}
	if r.decision("m1") != "" || len(r.vps.log()) != 0 {
		t.Error("the owner of another server has decided")
	}
}

func TestGrantOnAnUnreachableTargetForcesNothing(t *testing.T) {
	r := newMoveRig(t, hostWith(moveServer("surv", oldCopy("m1", "vps", "VPS"))), hostWith(moveServer("surv", nil)), toVPS(migrate.StateDone))
	st := r.accounts(t)
	giveRole(t, st, addUser(t, st, "owner"), access.RoleAdmin, access.Scope{Level: access.LevelServer, Node: "vps", Server: "surv"})
	c := r.cookieFor(t, st, "owner")
	if rec := r.as(c, "GET", "/migrations/m1", nil, true); rec.Code != http.StatusOK {
		t.Fatal(rec.Code)
	}
	r.agent.Close()
	if rec := r.as(c, "POST", "/migrations/m1/release", url.Values{"confirm": {"surv"}, "force": {"target"}}, true); !strings.Contains(trigger(rec), "The target node is unreachable") || len(r.local.log()) != 0 || r.decision("m1") != "" {
		t.Errorf("%s %v", trigger(rec), r.local.log())
	}
}
