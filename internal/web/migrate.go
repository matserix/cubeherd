package web

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"cubeherd/internal/access"
	"cubeherd/internal/api"
	"cubeherd/internal/manager"
	"cubeherd/internal/migrate"
	"cubeherd/internal/nodes"
	"cubeherd/internal/server"
)

// Moving servers between nodes. The work is done by migrate.Runner in the background; this file starts moves, shows
// them on every page and asks what becomes of the old copy. Requests about a running or completed move name the job
// and never a server: which node is the source and which the target always comes from the job.

const (
	moveCheckTime  = 15 * time.Minute // measuring a large server takes a while
	moveDecideTime = 40 * time.Minute // so does deleting one
	moveStateTime  = 5 * time.Second  // asking for the state of the new server
	moveNews       = 7 * 24 * time.Hour
)

// MoveOptions connects a migrate.Runner to the nodes, settings and accounts of the dashboard.
func (a *App) MoveOptions(path string) migrate.Options {
	return migrate.Options{
		Path: path,
		Node: func(id string) (migrate.Node, bool) {
			info, ok := a.Reg.Get(id)
			if !ok {
				return nil, false
			}
			return info.Node, true
		},
		BindIPs: func(node string) []string {
			_, _, ips, _ := a.nodeSettingsOf(node)
			return ips
		},
		// Accounts can be switched on and off at any time, so the store is looked up for every call.
		MoveGrants: func(from, to, server string) error {
			st := a.store()
			if st == nil {
				return nil
			}
			return st.MoveServerGrants(from, to, server)
		},
		Audit: func(j migrate.Job, action, outcome string) {
			node := j.From
			if outcome == access.OK {
				node = j.To
			}
			actor := j.Actor
			if actor == "" {
				actor = "system" // the move began before accounts were switched on
			}
			a.recordMove(access.Entry{ActorID: j.ActorID, Actor: actor, Action: action, Node: node, Outcome: outcome}, j)
		},
	}
}

// recordMove completes an audit entry with the move it is about.
func (a *App) recordMove(e access.Entry, j migrate.Job) {
	st := a.store()
	if st == nil {
		return
	}
	e.Server, e.Target = j.Server, j.FromName+" → "+j.ToName
	detail := []any{"move", j.ID, "from", j.From, "to", j.To}
	if j.Error != "" {
		detail = append(detail, "error", j.Error)
	}
	e.Detail = access.Detail(detail...)
	if err := st.Record(e); err != nil {
		log.Printf("audit: %v", err)
	}
}

// moveText translates Job.Error, Job.Waiting and the errors of the Runner.
func (a *App) moveText(s string) string {
	return migrate.Translate(s, func(s string) string { return a.t(s) })
}

// moveDetails reports whether the user may see the answers of the nodes, which can contain their addresses and paths.
// Rights on the server alone are not enough, a customer has those as well.
func moveDetails(p *access.Principal, from, to string) bool {
	return p.Can(access.ServerDelete, from, "") && (p.Can(access.ServerDelete, to, "") || p.Can(access.ServerCreate, to, ""))
}

// moveReason is moveText with as much detail as the user may see.
func (a *App) moveReason(p *access.Principal, j migrate.Job, s string) string {
	if s == "" || moveDetails(p, j.From, j.To) {
		return a.moveText(s)
	}
	if s = migrate.Brief(s); s == "" {
		return a.t(noAnswer)
	}
	return a.moveText(s)
}

const noAnswer = "Der Node hat nicht wie erwartet geantwortet"

// moveNodeError is the error of a request to one of the two nodes, with as much detail as the user may see.
func (a *App) moveNodeError(p *access.Principal, from, to string, err error) string {
	for _, known := range []error{server.ErrNotFound, manager.ErrMoving, manager.ErrBusy} {
		if errors.Is(err, known) {
			return a.t(known.Error())
		}
	}
	if !moveDetails(p, from, to) {
		return a.t(noAnswer)
	}
	return a.t(err.Error())
}

// ---------------- Display ----------------

// moveSteps say what a running move is doing; the values are translation keys.
var moveSteps = map[migrate.State]string{
	migrate.StatePrepare:  "Das Ziel wird vorbereitet",
	migrate.StateLock:     "Der Server wird gestoppt",
	migrate.StateCopy:     "Die Daten werden kopiert",
	migrate.StateVerify:   "Die Kopie wird geprüft",
	migrate.StateCommit:   "Der Server wird auf dem Ziel eingerichtet",
	migrate.StateStart:    "Der Server startet auf dem Ziel",
	migrate.StateFinish:   "Der Umzug wird abgeschlossen",
	migrate.StateRollback: "Der Umzug wird rückgängig gemacht",
}

// moveView is a job as one user sees it. Error and Waiting are translated.
type moveView struct {
	migrate.Job
	Step    string
	Decides bool // the user may cancel the move and decide about the old copy
	ToURL   string
	// What the banner offers.
	CanCancel, CanFinish, CanRelease bool
}

// movesData is what the layout shows on top of every page.
type movesData struct {
	Active []moveView
	Ask    []moveView // completed, and the user can decide about the old copy
	News   []moveView // failed, cancelled, or completed for users who cannot decide; can be dismissed
	Poll   string     // how often to ask again, "" = not at all
	Key    string     // changes whenever a move takes a step
}

// movePerm reports whether the user has perm on the server of a move, on either side. As long as the target does not
// have the server, a right on just this server there belongs to an earlier one with the same id and does not count.
func movePerm(p *access.Principal, perm access.Perm, j migrate.Job) bool {
	return p.Can(perm, j.From, j.Server) || onTarget(p, perm, j)
}

func onTarget(p *access.Principal, perm access.Perm, j migrate.Job) bool {
	if j.OnTarget {
		return p.Can(perm, j.To, j.Server)
	}
	return p.Can(perm, j.To, "")
}

func (a *App) moveView(p *access.Principal, j migrate.Job) moveView {
	v := moveView{Job: j, Step: moveSteps[j.State], Decides: movePerm(p, access.ServerDelete, j)}
	v.Error, v.Waiting = a.moveReason(p, j, j.Error), a.moveReason(p, j, j.Waiting)
	if j.OnTarget && p.Can(access.ServerView, j.To, j.Server) {
		v.ToURL = moveURL(j.To, j.Server)
	}
	if !v.Decides {
		return v
	}
	switch j.State {
	case migrate.StatePrepare, migrate.StateLock, migrate.StateCopy, migrate.StateVerify:
		v.CanCancel = true
	case migrate.StateFinish:
		v.CanFinish, v.CanRelease = j.SourceOnly, j.Waiting != "" && !j.SourceOnly
	case migrate.StateCommit, migrate.StateStart, migrate.StateRollback:
		v.CanRelease = j.Waiting != ""
	case migrate.StateDone:
		v.CanRelease = j.Releasing
	default:
		v.CanRelease = j.SourceLocked
	}
	return v
}

func moveURL(node, id string) string {
	return "/n/" + url.PathEscape(node) + "/s/" + url.PathEscape(id)
}

// moves collects the moves the user may see. It only reads the stored jobs and asks no node.
func (a *App) moves(p *access.Principal) (d movesData) {
	if a.Moves == nil {
		return d
	}
	var newer []migrate.Job
	for _, j := range a.Moves.Jobs() { // newest first
		outdated := slices.ContainsFunc(newer, func(n migrate.Job) bool {
			return n.Server == j.Server && (n.From == j.From || n.To == j.From)
		})
		newer = append(newer, j)
		if !movePerm(p, access.ServerView, j) {
			continue
		}
		v := a.moveView(p, j)
		fresh := !outdated && (j.SourceLocked || time.Since(j.Finished) < moveNews)
		switch {
		case j.Active():
			d.Active = append(d.Active, v)
		case j.State == migrate.StateDone && j.Decision != "" && !(j.Releasing && v.Decides):
			continue
		case j.State == migrate.StateDone && v.Decides:
			d.Ask = append(d.Ask, v)
		case fresh:
			d.News = append(d.News, v)
		default:
			continue
		}
		d.Key += j.ID + "-" + string(j.State)
		if j.SourceLocked {
			d.Key += "-locked"
		}
		d.Key += " "
	}
	switch {
	case len(d.Active) > 0:
		d.Poll = "3s"
	case len(d.Ask) > 0:
		d.Poll = "20s" // somebody else may answer
	}
	return d
}

func (a *App) movesPartial(w http.ResponseWriter, r *http.Request) {
	a.partial(w, "overview", "moves", a.moves(principalOf(r)))
}

// jobOf is the move a server on a node takes part in: the one that has locked it, else an active one.
func (a *App) jobOf(node string, s *server.Server) (migrate.Job, bool) {
	if a.Moves == nil {
		return migrate.Job{}, false
	}
	if s.Move != nil {
		return a.Moves.Get(s.Move.ID)
	}
	for _, j := range a.Moves.Jobs() {
		if j.Active() && j.Server == s.ID && (j.From == node || j.To == node) {
			return j, true
		}
	}
	return migrate.Job{}, false
}

// located returns s with the current place of the server in Move: it may have moved on since the lock was written.
// s itself stays as it is, because it can belong to the cache of the registry.
func (a *App) located(s *server.Server) *server.Server {
	if s == nil || s.Move == nil || a.Moves == nil {
		return s
	}
	j, ok := a.Moves.Get(s.Move.ID)
	if !ok || j.To == s.Move.To && j.ToName == s.Move.ToName {
		return s
	}
	c, mv := *s, *s.Move
	mv.To, mv.ToName = j.To, j.ToName
	c.Move = &mv
	return &c
}

// moveShown prepares a locked server for display. Its lock only knows how the move began, the job knows how it went on:
// the mark on the old copy may be missing, or the move ended and the lock is still there. The link to the new place is
// left out (To is empty) if the user may not open it.
func (a *App) moveShown(p *access.Principal, v api.View) api.View {
	if v.S.Move == nil {
		return v
	}
	s := *a.located(v.S)
	mv := *s.Move
	s.Move, v.S = &mv, &s
	if j, ok := a.jobOf(s.Node, v.S); ok {
		switch {
		case j.State == migrate.StateDone:
			mv.Phase = server.MoveMoved
		case !j.Active():
			mv.To, mv.ToName = "", ""
			if v.Status == server.StatusMoving {
				v.Status = server.StatusStopped
			}
		}
	}
	if mv.Phase == server.MoveMoved && (v.Status == server.StatusMoving || v.Status.Unknown()) {
		v.Status = server.StatusMoved // stays true while the node is unreachable
	}
	if mv.To != "" && !p.Can(access.ServerView, mv.To, s.ID) {
		mv.To = ""
	}
	return v
}

// moveHead is what the head of a server page knows about moves.
type moveHead struct {
	Offer  bool      // "Verschieben" makes sense for this user
	Busy   bool      // a move is under way
	Kind   string    // what the lock means: "moving", "undo", "moved", or "locked" after a move that ended without unlocking
	Job    *moveView // the move that locked this copy, nil if this dashboard does not know it
	ToName string
	ToURL  string // the server's new page, if the user may see it
}

// headPage is the data of the "srvHead" template, wherever it is rendered.
func (a *App) headPage(ctx context.Context, v manager.View) serverPage {
	d := serverPage{V: v, Disk: a.M.DiskUsage(v.S)}
	if a.Moves == nil {
		return d
	}
	p := principalFrom(ctx)
	j, ok := a.jobOf(a.NodeID, v.S)
	d.Move.Busy = ok && j.Active()
	if mv := v.S.Move; mv != nil {
		d.Move.Kind, d.Move.ToName = "moving", mv.ToName
		if mv.Phase == server.MoveMoved {
			d.Move.Kind = "moved"
			if p.Can(access.ServerView, mv.To, v.S.ID) {
				d.Move.ToURL = moveURL(mv.To, v.S.ID)
			}
		}
		if ok {
			view := a.moveView(p, j)
			d.Move.Job, d.Move.ToName = &view, j.ToName
			switch {
			case j.State == migrate.StateRollback:
				d.Move.Kind = "undo"
			case !j.Active() && j.State != migrate.StateDone:
				d.Move.Kind = "locked"
			}
		}
		return d
	}
	d.Move.Offer = p.Can(access.ServerDelete, a.NodeID, v.S.ID) && slices.ContainsFunc(a.Reg.List(), func(n nodes.Info) bool {
		return n.ID != a.NodeID && p.Can(access.ServerCreate, n.ID, "")
	})
	return d
}

// moveKey changes when the head of a server page has to be rendered again because of a move.
func (a *App) moveKey(s *server.Server) string {
	key := ""
	if s.Move != nil {
		key = s.Move.ID + s.Move.Phase
	}
	if j, ok := a.jobOf(a.NodeID, s); ok {
		key += fmt.Sprint(j.ID, j.State, j.Decision, j.SourceLocked, j.Superseded)
	}
	return key
}

// ---------------- Start ----------------

type moveTarget struct {
	ID, Name string
	Status   nodes.Status
}

type moveDialog struct {
	S       *server.Server
	Node    string // name of the source
	Targets []moveTarget
	Off     []moveTarget // nodes that would be a target if they were reachable and up to date
	To      string
	Port    int
	Moved   bool // the port differs because the old one is taken on the target
	BindIPs []string
	BindIP  string
	OldNode bool // the source's agent cannot move servers
	Update  bool // only the fields that depend on the target are replaced
}

// moveTargets lists where the user may move a server of the current node to. capable reports whether the current node
// can take part at all.
func (a *App) moveTargets(r *http.Request) (targets, off []moveTarget, capable bool) {
	p := principalOf(r)
	for _, n := range a.Reg.Refresh(r.Context(), false, 5*time.Second) {
		t := moveTarget{ID: n.ID, Name: n.Name, Status: n.Status}
		able := n.Status.State != nodes.Offline && n.Status.Transfer
		switch {
		case n.ID == a.NodeID:
			capable = able
		case !p.Can(access.ServerCreate, n.ID, ""):
		case able:
			targets = append(targets, t)
		default:
			off = append(off, t)
		}
	}
	return targets, off, capable
}

// movable loads the server of a request that wants to move it.
func (a *App) movable(w http.ResponseWriter, r *http.Request) (*server.Server, bool) {
	if a.Moves == nil {
		http.NotFound(w, r)
		return nil, false
	}
	s, ok := a.loadServer(w, r)
	if !ok {
		return nil, false
	}
	if s.Move != nil {
		fail(w, a.t(server.ErrMoving.Error()))
		return nil, false
	}
	return s, true
}

// moveDialog opens the start dialog. Choosing another node in it replaces only the fields that depend on the node.
func (a *App) moveDialog(w http.ResponseWriter, r *http.Request) {
	s, ok := a.movable(w, r)
	if !ok {
		return
	}
	d := moveDialog{S: s, Node: a.NodeName, Update: r.Header.Get("HX-Target") == "move-target"}
	var capable bool
	d.Targets, d.Off, capable = a.moveTargets(r)
	d.OldNode = !capable
	if d.OldNode || len(d.Targets) == 0 {
		a.partial(w, "server", "moveModal", d)
		return
	}
	d.To = d.Targets[0].ID
	if to := r.FormValue("to"); slices.ContainsFunc(d.Targets, func(t moveTarget) bool { return t.ID == to }) {
		d.To = to
	}
	d.Port = s.Port
	if dst, ok := a.Reg.Get(d.To); ok && dst.Node.PortTaken(s.Port, "") {
		if next := dst.Node.NextPort(""); next > 0 {
			d.Port, d.Moved = next, true
		}
	}
	_, _, d.BindIPs, d.BindIP = a.nodeSettingsOf(d.To)
	if d.Update {
		a.partial(w, "server", "moveTarget", d)
		return
	}
	a.partial(w, "server", "moveModal", d)
}

// moveForm reads and checks the form of the start dialog against the settings and rights on the chosen node.
func (a *App) moveForm(r *http.Request) (to nodes.Info, port int, bind string, err error) {
	targets, _, capable := a.moveTargets(r)
	id := r.FormValue("to")
	to, ok := a.Reg.Get(id)
	if !capable || !ok || !slices.ContainsFunc(targets, func(t moveTarget) bool { return t.ID == id }) {
		return to, 0, "", errors.New(a.t("Auf diesen Node kann der Server nicht umziehen."))
	}
	port, perr := strconv.Atoi(strings.TrimSpace(r.FormValue("port")))
	if perr != nil || port < 1 || port > 65535 {
		return to, 0, "", errors.New(a.t("Bitte einen gültigen Port angeben."))
	}
	bind = strings.TrimSpace(r.FormValue("bindIp"))
	if _, _, ips, _ := a.nodeSettingsOf(id); bind != "" && !slices.Contains(ips, bind) {
		return to, 0, "", errors.New(a.t("Diese IP-Adresse ist in den Einstellungen nicht hinterlegt."))
	}
	return to, port, bind, nil
}

type moveCheck struct {
	Errors, Warnings []string
	Bytes            int64
	To               string
}

// moveCheck asks both nodes whether the move can work. It can take minutes, so the dialog loads it on its own.
func (a *App) moveCheck(w http.ResponseWriter, r *http.Request) {
	s, ok := a.movable(w, r)
	if !ok {
		return
	}
	var d moveCheck
	show := func(err string) {
		if err != "" {
			d.Errors = append(d.Errors, err)
		}
		a.partial(w, "server", "moveCheck", d)
	}
	to, port, bind, err := a.moveForm(r)
	if err != nil {
		show(err.Error())
		return
	}
	d.To = to.Name
	ctx, cancel := context.WithTimeout(r.Context(), moveCheckTime)
	defer cancel()
	// The size does not depend on the target, so the dialog sends it back when only that changes. It is a display value
	// here: the move measures again.
	if d.Bytes, _ = strconv.ParseInt(r.FormValue("bytes"), 10, 64); d.Bytes <= 0 {
		src, err := a.M.TransferSource(ctx, s.ID)
		if err != nil {
			show(a.t("Die Größe des Servers ließ sich nicht bestimmen: %s", a.moveNodeError(principalOf(r), a.NodeID, to.ID, err)))
			return
		}
		d.Bytes = src.Bytes
	}
	// The same definition the runner sends: the target's own folder, and no lock.
	def := *s
	def.Port, def.BindIP, def.DataDir, def.DataVol, def.Move = port, bind, "", "", nil
	_, _, ips, _ := a.nodeSettingsOf(to.ID)
	rep, err := to.Node.TransferCheck(ctx, api.TransferCheck{Server: &def, Bytes: d.Bytes, BindIPs: ips})
	if err != nil {
		show(a.t("%s konnte nicht geprüft werden: %s", to.Name, a.moveNodeError(principalOf(r), a.NodeID, to.ID, err)))
		return
	}
	d.Errors, d.Warnings = rep.Errors, rep.Warnings
	show("")
}

func (a *App) moveStart(w http.ResponseWriter, r *http.Request) {
	s, ok := a.movable(w, r)
	if !ok {
		return
	}
	to, port, bind, err := a.moveForm(r)
	if err != nil {
		fail(w, err.Error())
		return
	}
	j := migrate.Job{Server: s.ID, Name: s.Name, From: a.NodeID, FromName: a.NodeName, To: to.ID, ToName: to.Name, Port: port, BindIP: bind}
	if p := principalOf(r); p != nil {
		j.ActorID, j.Actor = p.User.ID, p.User.Name
	}
	if _, err := a.Moves.Start(j); err != nil {
		fail(w, a.moveReason(principalOf(r), j, err.Error()))
		return
	}
	redirect(w, r, a.srvURL(s.ID))
}

// ---------------- Decisions ----------------

// moveJob loads the job of a request. Whoever may delete the server on either node decides about it: the rights on
// the server itself have moved to the target by the time the question comes up. For anyone else it does not exist.
func (a *App) moveJob(w http.ResponseWriter, r *http.Request) (migrate.Job, bool) {
	if a.Moves != nil {
		if j, ok := a.Moves.Get(r.PathValue("job")); ok {
			if a.mayDecide(r, j) {
				return j, true
			}
			a.recordDecision(r, j, string(access.ServerDelete), access.Denied)
		}
	}
	http.NotFound(w, r)
	return migrate.Job{}, false
}

// nodeRight reports whether the user may decide whatever server the target has now: with the right on the source or on
// all of the target.
func nodeRight(p *access.Principal, j migrate.Job) bool {
	return p.Can(access.ServerDelete, j.From, j.Server) || p.Can(access.ServerDelete, j.To, "")
}

// mayDecide is movePerm with a look at the target if a right on just the server there is all the user has: once the
// move has ended, another server can have taken its place, and the right is about that one. While the target does not
// answer nothing can be deleted, and moveRelease does not let such a user force anything. The banner relies on the
// stored job, because it is part of every page.
func (a *App) mayDecide(r *http.Request, j migrate.Job) bool {
	p := principalOf(r)
	if nodeRight(p, j) || !movePerm(p, access.ServerDelete, j) {
		return nodeRight(p, j)
	}
	return j.State != migrate.StateDone || a.targetPlace(r, j).Place != moveOther
}

func (a *App) recordDecision(r *http.Request, j migrate.Job, action, outcome string) {
	e := access.Entry{Action: action, Node: j.From, Outcome: outcome, IP: clientAddr(r)}
	if p := principalOf(r); p != nil {
		e.ActorID, e.Actor = p.User.ID, p.User.Name
	}
	a.recordMove(e, j)
}

// decided audits a decision and answers the request. app.js closes the dialog and refreshes the moves on
// "moves-changed"; htmx fires the events in alphabetical order on the button, so the toast is shown before that.
func (a *App) decided(w http.ResponseWriter, r *http.Request, j migrate.Job, action string, err error, msg string) {
	if err != nil {
		a.recordDecision(r, j, action, access.Fail)
		fail(w, a.moveReason(principalOf(r), j, err.Error()))
		return
	}
	a.recordDecision(r, j, action, access.OK)
	toast(w, msg, "ok", "moves-changed")
	w.WriteHeader(http.StatusNoContent)
}

// confirmed checks the server id that comes with a decision that cannot be undone.
func (a *App) confirmed(w http.ResponseWriter, r *http.Request, j migrate.Job) bool {
	if r.FormValue("confirm") != j.Server {
		a.fail(w, "Bestätigung stimmt nicht.")
		return false
	}
	return true
}

func (a *App) moveCancel(w http.ResponseWriter, r *http.Request) {
	if j, ok := a.moveJob(w, r); ok {
		a.decided(w, r, j, "server.move.cancel", a.Moves.Cancel(j.ID), a.t("Der Umzug wird abgebrochen."))
	}
}

func (a *App) moveKeep(w http.ResponseWriter, r *http.Request) {
	if j, ok := a.moveJob(w, r); ok {
		a.decided(w, r, j, "server.move.keep", a.Moves.Keep(j.ID), a.t("Die alte Kopie bleibt gesperrt auf %s.", j.FromName))
	}
}

func (a *App) moveDelete(w http.ResponseWriter, r *http.Request) {
	j, ok := a.moveJob(w, r)
	if !ok || !a.confirmed(w, r, j) {
		return
	}
	// Goes on when the page is closed, so that the decision is stored once the copy is gone.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), moveDecideTime)
	defer cancel()
	err := a.Moves.Delete(ctx, j.ID)
	if u, perr := url.Parse(r.Header.Get("HX-Current-URL")); err == nil && perr == nil && u.EscapedPath() == moveURL(j.From, j.Server) {
		// This was the page of the old copy, which no longer exists.
		a.recordDecision(r, j, "server.move.delete", access.OK)
		to := "/"
		if principalOf(r).Can(access.ServerView, j.To, j.Server) {
			to = moveURL(j.To, j.Server)
		}
		redirect(w, r, to)
		return
	}
	a.decided(w, r, j, "server.move.delete", err, a.t("Die alte Kopie auf %s ist gelöscht.", j.FromName))
}

// Where the server of a job is, seen from the target.
const (
	moveHere = "here"
	moveGone = "gone" // the target is sure that it does not have the server
	moveLost = "lost" // the target cannot be asked, whatever the reason
	// The target has another server with the same id. Nothing about it may pass for the moved one.
	moveOther = "other"
)

type movePlace struct {
	Place  string
	Status *nodes.Status // why the node counts as unreachable, nil if it is only the request that failed
	Err    string
	S      *server.Server
}

func (a *App) movePlace(ctx context.Context, j migrate.Job) movePlace {
	info, ok := a.Reg.Get(j.To)
	if !ok {
		return movePlace{Place: moveLost, Err: a.t("Der Node ist nicht eingerichtet")}
	}
	if !info.Local { // the registry knows the status of remote nodes only
		if st := a.Reg.Status(ctx, info.ID); st.State == nodes.Offline {
			return movePlace{Place: moveLost, Status: &st}
		}
	}
	s, err := info.Node.Server(j.Server)
	switch {
	case errors.Is(err, server.ErrNotFound):
		return movePlace{Place: moveGone}
	case err != nil:
		return movePlace{Place: moveLost, Err: a.moveNodeError(principalFrom(ctx), j.From, j.To, err)}
	}
	if !j.Same(s) {
		return movePlace{Place: moveOther}
	}
	return movePlace{Place: moveHere, S: s}
}

type moveAsk struct {
	moveView
	movePlace
	New  *manager.View // the server on the target, nil if its state is unknown
	Down bool          // it should run but does not
}

// moveAsk is the question what becomes of the old copy, with the current state of the new one.
func (a *App) moveAsk(w http.ResponseWriter, r *http.Request) {
	j, ok := a.moveJob(w, r)
	if !ok {
		return
	}
	if j.State != migrate.StateDone || j.Decision != "" { // somebody else was faster
		w.Header().Set("HX-Trigger", "moves-changed")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), moveStateTime)
	defer cancel()
	d := moveAsk{moveView: a.moveView(principalOf(r), j), movePlace: a.movePlace(ctx, j)}
	if d.Place == moveOther {
		d.ToURL = ""
	}
	if info, ok := a.Reg.Get(j.To); ok && d.Place == moveHere {
		if v := info.Node.View(ctx, d.S, false); v.Status != "" && !v.Status.Unknown() {
			d.New = &v
			d.Down = j.WasRunning && !d.S.Suspended && !v.Status.Up() && !v.Status.Busy()
		}
	}
	a.partial(w, "server", "moveAsk", d)
}

// Why using the original again has to be forced. The dialog explains the reason and sends it back, so that nobody
// confirms another risk than the one they have read about.
const (
	forceTarget     = "target"     // the target cannot be asked
	forceSource     = "source"     // the source cannot be reached: the move ends, the unlock follows later
	forceLocked     = "locked"     // the move has ended, but the original is still locked
	forceSuperseded = "superseded" // like locked, and the server is known to be on another node by now
	forceServer     = "server"     // a release has begun, but the target has the server
	forceReplaced   = "replaced"   // the target has another server with the same id
)

func forceReason(j migrate.Job, err error) string {
	switch {
	case errors.Is(err, migrate.ErrTargetUnreachable):
		return forceTarget
	case errors.Is(err, migrate.ErrSourceUnreachable):
		return forceSource
	case errors.Is(err, migrate.ErrTwoCopies) && j.Superseded:
		return forceSuperseded
	case errors.Is(err, migrate.ErrTwoCopies):
		return forceLocked
	case errors.Is(err, migrate.ErrTargetReplaced):
		return forceReplaced
	case errors.Is(err, migrate.ErrTargetHasServer) && j.Releasing:
		return forceServer
	}
	return ""
}

type moveRelease struct {
	moveView
	movePlace
	Force   string // see forceTarget
	Blocked string // why it is not possible at all: "working" or "server"
}

// moveReleaseDialog explains what using the original again means right now and asks for the server id.
func (a *App) moveReleaseDialog(w http.ResponseWriter, r *http.Request) {
	j, ok := a.moveJob(w, r)
	if !ok {
		return
	}
	if !j.Active() && !j.SourceLocked && (j.State != migrate.StateDone || j.Decision == migrate.DecisionDeleted || j.Decision == migrate.DecisionReleased) {
		w.Header().Set("HX-Trigger", "moves-changed")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	d := moveRelease{moveView: a.moveView(principalOf(r), j)}
	// The same distinctions as in Runner.Release, which has the last word.
	switch {
	case j.SourceLocked && j.Superseded:
		d.Force = forceSuperseded
	case j.SourceLocked:
		d.Force = forceLocked
	case j.ForceRelease:
		d.Force = forceSource
	default:
		d.movePlace = a.targetPlace(r, j)
		switch {
		case d.Place == moveLost:
			d.Force = forceTarget
		case j.Active():
			d.Blocked = "working"
		case d.Place == moveOther:
			d.Force = forceReplaced
		case d.Place == moveHere && j.Releasing:
			d.Force = forceServer
		case d.Place == moveHere:
			d.Blocked = "server"
		}
	}
	a.partial(w, "server", "moveRelease", d)
}

func (a *App) targetPlace(r *http.Request, j migrate.Job) movePlace {
	ctx, cancel := context.WithTimeout(r.Context(), moveStateTime)
	defer cancel()
	return a.movePlace(ctx, j)
}

func (a *App) moveRelease(w http.ResponseWriter, r *http.Request) {
	j, ok := a.moveJob(w, r)
	if !ok || !a.confirmed(w, r, j) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), moveDecideTime)
	defer cancel()
	const action = "server.move.release"
	// First without force: that does what is safe and otherwise says what the risk is right now.
	err := a.Moves.Release(ctx, j.ID, false)
	force := forceReason(j, err)
	if force == forceTarget && j.State == migrate.StateDone && !nodeRight(principalOf(r), j) {
		a.decided(w, r, j, action, err, "") // nobody can say whether the user's right is about this server
		return
	}
	if force != "" && force != r.FormValue("force") {
		a.recordDecision(r, j, action, access.Fail)
		d := moveRelease{moveView: a.moveView(principalOf(r), j), Force: force}
		if force == forceTarget {
			d.movePlace = a.targetPlace(r, j)
		}
		a.partial(w, "server", "moveRelease", d)
		return
	}
	if force != "" {
		err = a.Moves.Release(ctx, j.ID, true)
	}
	msg := a.t("Das Original auf %s lässt sich wieder verwenden.", j.FromName)
	switch {
	case force == forceSource:
		msg = a.t("Der Umzug ist beendet. Das Original wird entsperrt, sobald %s wieder erreichbar ist.", j.FromName)
	case (force == forceLocked || force == forceSuperseded) && errors.Is(err, migrate.ErrSourceUnreachable):
		err = nil // the decision is stored, the runner carries it out
		msg = a.t("Das Original wird entsperrt, sobald %s wieder erreichbar ist.", j.FromName)
	case j.Active():
		msg = a.t("Der Umzug wird aufgegeben und das Original freigegeben.")
	}
	a.decided(w, r, j, action, err, msg)
}
