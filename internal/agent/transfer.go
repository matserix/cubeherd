package agent

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"

	"cubeherd/internal/api"
	"cubeherd/internal/server"
)

// The steps of moving a server to another node (see node.Transfer). A request lasts as long as its step, which may be
// minutes without any traffic. Its context ends when the dashboard goes away.
//
// Definitions may contain secrets, so they travel in the body and are never logged.
func (a *Agent) transferRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/transfer/check", a.transferCheck)
	mux.HandleFunc("GET /v1/transfer/{id}/source", a.transferSource)
	mux.HandleFunc("POST /v1/transfer/{id}/prepare", a.transferDefinition(a.B.TransferPrepare))
	mux.HandleFunc("POST /v1/transfer/{id}/lock", a.transferLock)
	mux.HandleFunc("POST /v1/transfer/{id}/unlock", a.transferUnlock)
	mux.HandleFunc("POST /v1/transfer/{id}/moved", a.transferStep(a.B.TransferMoved))
	mux.HandleFunc("GET /v1/transfer/{id}/export", a.transferExport)
	mux.HandleFunc("PUT /v1/transfer/{id}/import", a.transferImport)
	mux.HandleFunc("GET /v1/transfer/{id}/digest", a.transferDigest)
	mux.HandleFunc("POST /v1/transfer/{id}/commit", a.transferDefinition(a.B.TransferCommit))
	mux.HandleFunc("POST /v1/transfer/{id}/start", a.transferStart)
	mux.HandleFunc("POST /v1/transfer/{id}/finish", a.transferStep(a.B.TransferFinish))
	mux.HandleFunc("POST /v1/transfer/{id}/abort", a.transferStep(a.B.TransferAbort))
	mux.HandleFunc("DELETE /v1/transfer/{id}", a.transferStep(a.B.TransferDelete))
}

func move(r *http.Request) string { return r.URL.Query().Get("move") }
func part(r *http.Request) string { return r.URL.Query().Get("part") }

// done answers a step that returns nothing but an error.
func done(w http.ResponseWriter, err error) {
	if err != nil {
		fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// decodeAll is decode for steps that take long: net/http only notices that the dashboard has gone away once the
// body was read to its end.
func decodeAll(w http.ResponseWriter, r *http.Request, v any) bool {
	if !decode(w, r, v) {
		return false
	}
	if _, err := io.Copy(io.Discard, r.Body); err != nil {
		writeErr(w, http.StatusBadRequest, "", "invalid request body: "+err.Error())
		return false
	}
	return true
}

// transferStep handles the steps that only need the server and the move.
func (a *Agent) transferStep(fn func(ctx context.Context, id, move string) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { done(w, fn(r.Context(), r.PathValue("id"), move(r))) }
}

// transferDefinition handles the steps that receive the server's definition.
func (a *Agent) transferDefinition(fn func(ctx context.Context, s *server.Server, move string) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var s server.Server
		if !decodeAll(w, r, &s) {
			return
		}
		if s.ID != r.PathValue("id") {
			writeErr(w, http.StatusBadRequest, "", "server id does not match the path")
			return
		}
		done(w, fn(r.Context(), &s, move(r)))
	}
}

func (a *Agent) transferSource(w http.ResponseWriter, r *http.Request) {
	src, err := a.B.TransferSource(r.Context(), r.PathValue("id"))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, src)
}

func (a *Agent) transferCheck(w http.ResponseWriter, r *http.Request) {
	var c api.TransferCheck
	if !decodeAll(w, r, &c) {
		return
	}
	rep, err := a.B.TransferCheck(r.Context(), c)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rep)
}

func (a *Agent) transferLock(w http.ResponseWriter, r *http.Request) {
	var mv server.Move
	if !decodeAll(w, r, &mv) {
		return
	}
	s, err := a.B.TransferLock(r.Context(), r.PathValue("id"), mv)
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s)
}

func (a *Agent) transferUnlock(w http.ResponseWriter, r *http.Request) {
	done(w, a.B.TransferUnlock(r.Context(), r.PathValue("id"), move(r), flag(r, "start")))
}

func (a *Agent) transferExport(w http.ResponseWriter, r *http.Request) {
	streamTo(w, "application/x-tar", func(out io.Writer) error {
		fw := &flushFirst{w: out, flush: http.NewResponseController(w).Flush}
		err := a.B.TransferExport(r.Context(), r.PathValue("id"), move(r), part(r), fw)
		if err != nil && fw.started {
			// streamTo now cuts the connection, which cannot carry the reason.
			log.Printf("transfer: export of %q, part %q, broke off: %q", r.PathValue("id"), part(r), err)
		}
		return err
	})
}

// flushFirst sends the first write right away. Without any answer the dashboard's HTTP client would take a cut
// connection for a stale one and repeat the request, and with it the export.
type flushFirst struct {
	w       io.Writer
	flush   func() error
	started bool
}

func (f *flushFirst) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if !f.started {
		f.started = true
		if err == nil {
			err = f.flush()
		}
	}
	return n, err
}

// transferImport has no size limit: TransferCheck has compared the size with the free space.
func (a *Agent) transferImport(w http.ResponseWriter, r *http.Request) {
	err := a.B.TransferImport(r.Context(), r.PathValue("id"), move(r), part(r), r.Body)
	if err == nil {
		// The reader of an archive may stop before the end of the body. Only there it is certain that nothing is missing.
		if _, err = io.Copy(io.Discard, r.Body); err != nil {
			err = fmt.Errorf("the data broke off: %w", err)
		}
	}
	if err != nil {
		// Otherwise net/http would wait for more of the body before it answers, and the sender may have nothing yet.
		w.Header().Set("Connection", "close")
	}
	done(w, err)
}

func (a *Agent) transferDigest(w http.ResponseWriter, r *http.Request) {
	sum, err := a.B.TransferDigest(r.Context(), r.PathValue("id"), move(r), part(r))
	if err != nil {
		fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"SHA256": sum})
}

// transferStart answers 200 even when the start failed, because ran matters as well then.
func (a *Agent) transferStart(w http.ResponseWriter, r *http.Request) {
	ran, err := a.B.TransferStart(r.Context(), r.PathValue("id"), move(r))
	out := api.TransferStarted{Ran: ran}
	if err != nil {
		_, e := wireError(err)
		out.Error = &e
	}
	writeJSON(w, http.StatusOK, out)
}
