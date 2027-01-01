package agent_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cubeherd/internal/agent"
	"cubeherd/internal/api"
	"cubeherd/internal/manager"
	"cubeherd/internal/remote"
	"cubeherd/internal/server"
)

const moveID = "0123456789abcdef"

// mover records the calls that reach the backend. export, imp and wait replace the default behaviour.
type mover struct {
	fake
	calls  []string
	def    *server.Server
	check  api.TransferCheck
	mv     server.Move
	ran    bool
	export func(ctx context.Context, w io.Writer) error
	imp    func(ctx context.Context, r io.Reader) error
	wait   func(ctx context.Context) error // runs in every method without a stream
}

func (m *mover) call(ctx context.Context, format string, args ...any) error {
	m.calls = append(m.calls, fmt.Sprintf(format, args...))
	if m.wait != nil {
		return m.wait(ctx)
	}
	return m.err
}

func (m *mover) TransferSource(ctx context.Context, id string) (api.TransferSource, error) {
	return api.TransferSource{Bytes: 5 << 40, Running: true, ExternalData: "/mnt/x"}, m.call(ctx, "source %s", id)
}
func (m *mover) TransferCheck(ctx context.Context, c api.TransferCheck) (api.TransferReport, error) {
	m.check = c
	return api.TransferReport{Errors: []string{"e"}, Warnings: []string{"w"}}, m.call(ctx, "check")
}
func (m *mover) TransferPrepare(ctx context.Context, s *server.Server, move string) error {
	m.def = s
	return m.call(ctx, "prepare %s %s", s.ID, move)
}
func (m *mover) TransferLock(ctx context.Context, id string, mv server.Move) (*server.Server, error) {
	m.mv = mv
	if err := m.call(ctx, "lock %s", id); err != nil {
		return nil, err
	}
	return &server.Server{ID: id, Name: "Locked", Move: &mv}, nil
}
func (m *mover) TransferUnlock(ctx context.Context, id, move string, start bool) error {
	return m.call(ctx, "unlock %s %s %v", id, move, start)
}
func (m *mover) TransferMoved(ctx context.Context, id, move string) error {
	return m.call(ctx, "moved %s %s", id, move)
}
func (m *mover) TransferExport(ctx context.Context, id, move, part string, w io.Writer) error {
	if m.export != nil {
		return m.export(ctx, w)
	}
	_, _ = io.WriteString(w, "exported")
	return m.call(ctx, "export %s %s %s", id, move, part)
}
func (m *mover) TransferImport(ctx context.Context, id, move, part string, r io.Reader) error {
	if m.imp != nil {
		return m.imp(ctx, r)
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	return m.call(ctx, "import %s %s %s %s", id, move, part, b)
}
func (m *mover) TransferDigest(ctx context.Context, id, move, part string) (string, error) {
	return "abc", m.call(ctx, "digest %s %s %s", id, move, part)
}
func (m *mover) TransferCommit(ctx context.Context, s *server.Server, move string) error {
	m.def = s
	return m.call(ctx, "commit %s %s", s.ID, move)
}
func (m *mover) TransferStart(ctx context.Context, id, move string) (bool, error) {
	return m.ran, m.call(ctx, "start %s %s", id, move)
}
func (m *mover) TransferFinish(ctx context.Context, id, move string) error {
	return m.call(ctx, "finish %s %s", id, move)
}
func (m *mover) TransferAbort(ctx context.Context, id, move string) error {
	return m.call(ctx, "abort %s %s", id, move)
}
func (m *mover) TransferDelete(ctx context.Context, id, move string) error {
	return m.call(ctx, "delete %s %s", id, move)
}

// serveMover runs the agent the way cmd/cubeherd does (ServeTLS, which also offers HTTP/2). proto holds the
// protocol of the last request.
func serveMover(t *testing.T, m *mover) (c *remote.Client, base string, proto *atomic.Value) {
	t.Helper()
	cert, err := agent.LoadOrCreateCert(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := agent.New(m, agent.NewToken("tok"), "9.9.9", "/srv/cubeherd").Server("", cert)
	proto = new(atomic.Value)
	h := srv.Handler
	srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proto.Store(r.Proto)
		h.ServeHTTP(w, r)
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.ServeTLS(ln, "", "")
	t.Cleanup(func() { srv.Close() })
	c, err = remote.New(ln.Addr().String(), "tok", api.Fingerprint(cert.Certificate[0]))
	if err != nil {
		t.Fatal(err)
	}
	return c, "https://" + ln.Addr().String(), proto
}

// transferCalls runs every method except the two streams.
func transferCalls(c *remote.Client) map[string]func(ctx context.Context) error {
	s := &server.Server{ID: "survival"}
	return map[string]func(ctx context.Context) error{
		"source": func(ctx context.Context) error { _, err := c.TransferSource(ctx, "survival"); return err },
		"check": func(ctx context.Context) error {
			_, err := c.TransferCheck(ctx, api.TransferCheck{Server: s})
			return err
		},
		"prepare": func(ctx context.Context) error { return c.TransferPrepare(ctx, s, moveID) },
		"lock": func(ctx context.Context) error {
			_, err := c.TransferLock(ctx, "survival", server.Move{ID: moveID})
			return err
		},
		"unlock": func(ctx context.Context) error { return c.TransferUnlock(ctx, "survival", moveID, true) },
		"moved":  func(ctx context.Context) error { return c.TransferMoved(ctx, "survival", moveID) },
		"digest": func(ctx context.Context) error {
			_, err := c.TransferDigest(ctx, "survival", moveID, api.PartData)
			return err
		},
		"commit": func(ctx context.Context) error { return c.TransferCommit(ctx, s, moveID) },
		"start":  func(ctx context.Context) error { _, err := c.TransferStart(ctx, "survival", moveID); return err },
		"finish": func(ctx context.Context) error { return c.TransferFinish(ctx, "survival", moveID) },
		"abort":  func(ctx context.Context) error { return c.TransferAbort(ctx, "survival", moveID) },
		"delete": func(ctx context.Context) error { return c.TransferDelete(ctx, "survival", moveID) },
	}
}

func within(t *testing.T, what string, ch <-chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not end", what)
		return nil
	}
}

func TestTransferReachesBackend(t *testing.T) {
	m := &mover{ran: true}
	c, _, proto := serveMover(t, m)
	ctx := context.Background()

	if in, err := c.Info(ctx); err != nil || !in.Transfer {
		t.Fatalf("Info = %+v, %v; Transfer must be set", in, err)
	}
	src, err := c.TransferSource(ctx, "survival")
	if err != nil || src != (api.TransferSource{Bytes: 5 << 40, Running: true, ExternalData: "/mnt/x"}) {
		t.Fatalf("source = %+v, %v", src, err)
	}
	def := &server.Server{ID: "survival", Name: "Survival", Port: 25570, BindIP: "10.0.0.1", MemoryGB: 4}
	chk := api.TransferCheck{Server: def, Bytes: 7, BindIPs: []string{"10.0.0.1"}}
	rep, err := c.TransferCheck(ctx, chk)
	if err != nil || !reflect.DeepEqual(rep, api.TransferReport{Errors: []string{"e"}, Warnings: []string{"w"}}) || !reflect.DeepEqual(m.check, chk) {
		t.Fatalf("check = %+v, %v; backend got %+v", rep, err, m.check)
	}
	if err := c.TransferPrepare(ctx, def, moveID); err != nil || !reflect.DeepEqual(m.def, def) {
		t.Fatalf("prepare = %v, backend got %+v", err, m.def)
	}
	mv := server.Move{ID: moveID, Phase: server.MoveMoving, To: "vps", ToName: "Büro & Co", WasRunning: true}
	s, err := c.TransferLock(ctx, "survival", mv)
	if err != nil || s.Name != "Locked" || s.Move == nil || *s.Move != mv || m.mv != mv {
		t.Fatalf("lock = %+v, %v; backend got %+v", s, err, m.mv)
	}
	var out bytes.Buffer
	if err := c.TransferExport(ctx, "survival", moveID, api.PartData, &out); err != nil || out.String() != "exported" {
		t.Fatalf("export = %q, %v", out.String(), err)
	}
	if err := c.TransferImport(ctx, "survival", moveID, api.PartBackups, strings.NewReader("payload")); err != nil {
		t.Fatal(err)
	}
	if d, err := c.TransferDigest(ctx, "survival", moveID, api.PartData); err != nil || d != "abc" {
		t.Fatalf("digest = %q, %v", d, err)
	}
	m.def = nil
	if err := c.TransferCommit(ctx, def, moveID); err != nil || !reflect.DeepEqual(m.def, def) {
		t.Fatalf("commit = %v, backend got %+v", err, m.def)
	}
	if ran, err := c.TransferStart(ctx, "survival", moveID); err != nil || !ran {
		t.Fatalf("start = %v, %v", ran, err)
	}
	for _, err := range []error{
		c.TransferUnlock(ctx, "survival", moveID, true), c.TransferUnlock(ctx, "survival", moveID, false),
		c.TransferMoved(ctx, "survival", moveID), c.TransferFinish(ctx, "survival", moveID),
		c.TransferAbort(ctx, "survival", moveID), c.TransferDelete(ctx, "survival", moveID),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	id := "survival " + moveID
	want := []string{"source survival", "check", "prepare " + id, "lock survival", "export " + id + " data",
		"import " + id + " backups payload", "digest " + id + " data", "commit " + id, "start " + id,
		"unlock " + id + " true", "unlock " + id + " false", "moved " + id, "finish " + id, "abort " + id, "delete " + id}
	if !reflect.DeepEqual(m.calls, want) {
		t.Fatalf("calls:\n%q\nwant\n%q", m.calls, want)
	}
	// The other tests rely on this being what the dashboard really uses.
	if p := proto.Load(); p != "HTTP/1.1" {
		t.Fatalf("the client negotiated %v", p)
	}
}

func TestTransferKeepsErrors(t *testing.T) {
	m := &mover{}
	c, _, _ := serveMover(t, m)
	calls := transferCalls(c)
	calls["import"] = func(ctx context.Context) error {
		return c.TransferImport(ctx, "survival", moveID, api.PartData, strings.NewReader("x"))
	}
	calls["export"] = func(ctx context.Context) error {
		return c.TransferExport(ctx, "survival", moveID, api.PartData, io.Discard)
	}
	m.export = func(context.Context, io.Writer) error { return m.err }
	for name, call := range calls {
		for _, want := range []error{manager.ErrBusy, manager.ErrMoving, manager.ErrHasRun, server.ErrNotFound} {
			m.err = want
			if err := call(context.Background()); !errors.Is(err, want) {
				t.Errorf("%s = %v, want %v", name, err, want)
			}
		}
		m.err = errors.New("no space left")
		if err := call(context.Background()); err == nil || err.Error() != "no space left" {
			t.Errorf("%s: text lost: %v", name, err)
		}
	}
}

// ran decides whether the target may be rolled back, so it is only false when the agent says so.
func TestTransferStartReportsRan(t *testing.T) {
	m := &mover{}
	c, _, _ := serveMover(t, m)
	ctx := context.Background()
	for _, ran := range []bool{true, false} {
		for _, want := range []error{nil, manager.ErrBusy, manager.ErrMoving, manager.ErrHasRun, server.ErrNotFound} {
			m.ran, m.err = ran, want
			if got, err := c.TransferStart(ctx, "survival", moveID); got != ran || !errors.Is(err, want) {
				t.Errorf("start = %v, %v; want %v, %v", got, err, ran, want)
			}
		}
	}
	for name, h := range map[string]http.HandlerFunc{
		"cut":     func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
		"garbage": func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `{"Ran":fal`) },
		"500":     func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "", 500) },
		"old":     http.NotFound,
	} {
		if ran, err := foreignAgent(t, h).TransferStart(ctx, "survival", moveID); !ran || err == nil {
			t.Errorf("%s: start = %v, %v; want true and an error", name, ran, err)
		}
	}
	empty := foreignAgent(t, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "{}") })
	if ran, _ := empty.TransferStart(ctx, "survival", moveID); !ran {
		t.Error("an answer without Ran counts as never ran")
	}
}

// foreignAgent is a client for something that answers like h.
func foreignAgent(t *testing.T, h http.HandlerFunc) *remote.Client {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	c, err := remote.New(srv.URL, "tok", api.Fingerprint(srv.Certificate().Raw))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestTransferOnOldAgent(t *testing.T) {
	c := foreignAgent(t, http.NotFound)
	calls := transferCalls(c)
	calls["import"] = func(ctx context.Context) error {
		return c.TransferImport(ctx, "survival", moveID, api.PartData, strings.NewReader("x"))
	}
	calls["export"] = func(ctx context.Context) error {
		return c.TransferExport(ctx, "survival", moveID, api.PartData, io.Discard)
	}
	for name, call := range calls {
		if err := call(context.Background()); !errors.Is(err, remote.ErrUnsupported) {
			t.Errorf("%s = %v, want ErrUnsupported", name, err)
		}
	}
}

func TestTransferRefusesForeignDefinition(t *testing.T) {
	m := &mover{}
	_, base, _ := serveMover(t, m)
	for _, step := range []string{"prepare", "commit"} {
		for _, body := range []string{`{"id":"other"}`, `null`, `{`} {
			resp, err := request(t, false, "POST", base+"/v1/transfer/survival/"+step+"?move="+moveID, strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest || len(m.calls) != 0 {
				t.Errorf("%s with %s: status %d, calls %q", step, body, resp.StatusCode, m.calls)
			}
		}
	}
}

// request talks to the agent without the remote client, over HTTP/1.1 or HTTP/2.
func request(t *testing.T, h2 bool, method, url string, body io.Reader) (*http.Response, error) {
	t.Helper()
	tr := &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, ForceAttemptHTTP2: h2}
	t.Cleanup(tr.CloseIdleConnections)
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set(api.Header, "1")
	return (&http.Client{Transport: tr}).Do(req)
}

// pattern produces n bytes and then err (io.EOF for a normal end).
type pattern struct {
	n    int64
	pos  byte
	err  error
	each func()
}

func (p *pattern) Read(b []byte) (int, error) {
	if p.n == 0 {
		return 0, p.err
	}
	if p.each != nil {
		p.each()
	}
	n := int(min(int64(len(b)), p.n))
	for i := range b[:n] {
		b[i] = p.pos + byte(i)
	}
	p.pos += byte(n)
	p.n -= int64(n)
	return n, nil
}

func TestTransferExportThatBreaksOff(t *testing.T) {
	m := &mover{}
	c, base, proto := serveMover(t, m)
	for _, size := range []int64{1, 5 << 20} {
		m.export = func(_ context.Context, w io.Writer) error {
			_, err := io.Copy(w, &pattern{n: size, err: errors.New("disk vanished")})
			return err
		}
		if err := c.TransferExport(context.Background(), "survival", moveID, api.PartData, io.Discard); err == nil {
			t.Errorf("%d bytes: a truncated export looked complete", size)
		}
		resp, err := request(t, true, "GET", base+"/v1/transfer/survival/export?move="+moveID+"&part=data", nil)
		if err == nil {
			_, err = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		if err == nil || proto.Load() != "HTTP/2.0" {
			t.Errorf("%d bytes over %v: a truncated export looked complete", size, proto.Load())
		}
	}
}

// syncBuffer collects the log, which the agent writes from another goroutine.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// Go repeats a GET when a used connection ends without any answer. That would start a second export.
func TestTransferExportFailsOnlyOnce(t *testing.T) {
	var logged syncBuffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	var calls atomic.Int32
	m := &mover{export: func(_ context.Context, w io.Writer) error {
		calls.Add(1)
		_, _ = io.WriteString(w, "few bytes")
		return errors.New("tar: world/r.0.0.mca: read error\nsecond line")
	}}
	c, _, _ := serveMover(t, m)
	ctx := context.Background()
	if err := c.TransferMoved(ctx, "survival", moveID); err != nil { // leaves a connection to reuse
		t.Fatal(err)
	}
	if err := c.TransferExport(ctx, "survival", moveID, api.PartData, io.Discard); err == nil {
		t.Fatal("a truncated export looked complete")
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("the export ran %d times", n)
	}
	// The client cannot learn the reason any more, so the agent's log has it, on one line.
	if l := logged.String(); strings.Count(l, "\n") != 1 || !strings.Contains(l, `"survival"`) || !strings.Contains(l, `"data"`) || !strings.Contains(l, "world/r.0.0.mca: read error") {
		t.Errorf("log = %q", l)
	}
	// Before the first byte the client gets the reason itself.
	m.export = func(context.Context, io.Writer) error { return manager.ErrBusy }
	if err := c.TransferExport(ctx, "survival", moveID, api.PartData, io.Discard); !errors.Is(err, manager.ErrBusy) {
		t.Errorf("early failure = %v", err)
	}
}

func TestTransferImportThatBreaksOff(t *testing.T) {
	broken := errors.New("source gone")
	m := &mover{}
	c, base, proto := serveMover(t, m)
	seen := make(chan error, 1)
	for name, imp := range map[string]func(context.Context, io.Reader) error{
		"reads all": func(_ context.Context, r io.Reader) error {
			_, err := io.Copy(io.Discard, r)
			seen <- err
			return err
		},
		// tar may stop before the end of its input, and its exit code then says nothing about the rest.
		"stops early": func(_ context.Context, r io.Reader) error {
			_, _ = io.CopyN(io.Discard, r, 10)
			seen <- broken
			return nil
		},
	} {
		m.imp = imp
		for _, size := range []int64{100, 5 << 20} {
			err := c.TransferImport(context.Background(), "survival", moveID, api.PartData, &pattern{n: size, err: broken})
			if !errors.Is(err, broken) {
				t.Errorf("%s, %d bytes: import = %v, want the sender's error", name, size, err)
			}
			if err := within(t, "import", seen); err == nil {
				t.Errorf("%s, %d bytes: the backend saw a clean end", name, size)
			}
			resp, err := request(t, true, "PUT", base+"/v1/transfer/survival/import?move="+moveID+"&part=data", &pattern{n: size, err: broken})
			if err == nil {
				resp.Body.Close()
				if resp.StatusCode < 300 {
					t.Errorf("%s, %d bytes: success over HTTP/2", name, size)
				}
			}
			if err := within(t, "import", seen); err == nil || proto.Load() != "HTTP/2.0" {
				t.Errorf("%s, %d bytes: the backend saw a clean end over %v", name, size, proto.Load())
			}
		}
	}
}

// The agent itself must not report success for a body without its end. The remote client would hide that, because it
// knows that its reader failed.
func TestTransferImportAnswersOnlyAfterTheEnd(t *testing.T) {
	m := &mover{imp: func(_ context.Context, r io.Reader) error {
		_, _ = io.CopyN(io.Discard, r, 3)
		return nil
	}}
	_, base, _ := serveMover(t, m)
	for end, want := range map[string]string{"0\r\n\r\n": " 204 ", "": " 500 "} {
		conn, err := tls.Dial("tcp", strings.TrimPrefix(base, "https://"), &tls.Config{InsecureSkipVerify: true})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		fmt.Fprintf(conn, "PUT /v1/transfer/survival/import?move=%s&part=data HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer tok\r\n%s: 1\r\nTransfer-Encoding: chunked\r\n\r\n3\r\nabc\r\n%s", moveID, api.Header, end)
		conn.CloseWrite()
		b, _ := io.ReadAll(conn)
		if line, _, _ := strings.Cut(string(b), "\n"); !strings.Contains(line, want) {
			t.Errorf("end %q: answer %q, want%s", end, line, want)
		}
	}
}

// A refusal must reach the dashboard at once, although the source may not have sent anything yet.
func TestTransferImportRefusedEarly(t *testing.T) {
	m := &mover{imp: func(context.Context, io.Reader) error { return manager.ErrBusy }}
	c, _, _ := serveMover(t, m)
	silent, w := io.Pipe()
	defer w.Close()
	for name, r := range map[string]io.Reader{"silent": silent, "endless": &pattern{n: 1 << 50}} {
		done := make(chan error, 1)
		go func() { done <- c.TransferImport(context.Background(), "survival", moveID, api.PartData, r) }()
		if err := within(t, name, done); !errors.Is(err, manager.ErrBusy) {
			t.Errorf("%s sender: %v, want ErrBusy", name, err)
		}
	}
}

func TestTransferCancelReachesAgent(t *testing.T) {
	m := &mover{}
	c, _, _ := serveMover(t, m)
	calls := transferCalls(c)
	calls["export"] = func(ctx context.Context) error {
		return c.TransferExport(ctx, "survival", moveID, api.PartData, io.Discard)
	}
	calls["import"] = func(ctx context.Context) error {
		r, w := io.Pipe() // sends a little and then nothing
		go w.Write([]byte("some"))
		return c.TransferImport(ctx, "survival", moveID, api.PartData, r)
	}
	calls["import, all sent"] = func(ctx context.Context) error {
		return c.TransferImport(ctx, "survival", moveID, api.PartBackups, strings.NewReader("all"))
	}
	for name, call := range calls {
		started, ended := make(chan error, 1), make(chan error, 1)
		block := func(ctx context.Context) error {
			started <- nil
			<-ctx.Done()
			ended <- nil
			return ctx.Err()
		}
		m.wait = block
		m.export = func(ctx context.Context, w io.Writer) error {
			_, _ = w.Write(make([]byte, 1<<20))
			return block(ctx)
		}
		m.imp = func(ctx context.Context, r io.Reader) error {
			started <- nil
			_, _ = io.Copy(io.Discard, r)
			<-ctx.Done()
			ended <- nil
			return ctx.Err()
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- call(ctx) }()
		_ = within(t, name+" (start)", started)
		cancel()
		if err := within(t, name, done); !errors.Is(err, context.Canceled) {
			t.Errorf("%s = %v, want context.Canceled", name, err)
		}
		_ = within(t, name+" on the agent", ended)
	}
}

func TestTransferIgnoresDefaultTimeout(t *testing.T) {
	slow := func(context.Context) error { time.Sleep(150 * time.Millisecond); return nil }
	m := &mover{wait: slow, export: func(ctx context.Context, _ io.Writer) error { return slow(ctx) },
		imp: func(ctx context.Context, _ io.Reader) error { return slow(ctx) }}
	c, _, _ := serveMover(t, m)
	c.Timeout = 20 * time.Millisecond
	calls := transferCalls(c)
	calls["export"] = func(ctx context.Context) error {
		return c.TransferExport(ctx, "survival", moveID, api.PartData, io.Discard)
	}
	calls["import"] = func(ctx context.Context) error {
		return c.TransferImport(ctx, "survival", moveID, api.PartData, strings.NewReader("x"))
	}
	for name, call := range calls {
		if err := call(context.Background()); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestTransferIsStreamed(t *testing.T) {
	const size, limit = 64 << 20, 16 << 20
	h := sha256.New()
	if _, err := io.Copy(h, &pattern{n: size, err: io.EOF}); err != nil {
		t.Fatal(err)
	}
	want := hex.EncodeToString(h.Sum(nil))
	var peak uint64
	reads := 0
	sample := func() {
		if reads++; reads%32 == 0 {
			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			peak = max(peak, ms.HeapAlloc)
		}
	}
	got := sha256.New()
	m := &mover{
		export: func(_ context.Context, w io.Writer) error {
			_, err := io.Copy(w, &pattern{n: size, err: io.EOF, each: sample})
			return err
		},
		imp: func(_ context.Context, r io.Reader) error { _, err := io.Copy(got, r); return err },
	}
	c, _, _ := serveMover(t, m)
	out := sha256.New()
	for name, run := range map[string]func() (string, error){
		"export": func() (string, error) {
			err := c.TransferExport(context.Background(), "survival", moveID, api.PartData, out)
			return hex.EncodeToString(out.Sum(nil)), err
		},
		"import": func() (string, error) {
			err := c.TransferImport(context.Background(), "survival", moveID, api.PartData, &pattern{n: size, err: io.EOF, each: sample})
			return hex.EncodeToString(got.Sum(nil)), err
		},
	} {
		runtime.GC()
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		peak, reads = 0, 0
		sum, err := run()
		if err != nil || sum != want {
			t.Fatalf("%s: %v, hash %s, want %s", name, err, sum, want)
		}
		if peak == 0 || peak > ms.HeapAlloc+limit {
			t.Errorf("%s: heap grew from %d to %d bytes", name, ms.HeapAlloc, peak)
		}
	}
}
