package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"

	"cubeherd/internal/api"
	"cubeherd/internal/server"
)

// Moving a server (see node.Transfer). The steps may take minutes without any traffic, so none of them has a time
// limit of its own: only the caller's context ends them.

func transferPath(id, step, move string) string {
	return "/v1/transfer/" + esc(id) + step + "?" + q("move", move)
}

// step sends a request with an optional JSON body and decodes an optional JSON reply, without the default timeout.
func (c *Client) step(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	return c.upload(ctx, method, path, body, out)
}

func (c *Client) TransferSource(ctx context.Context, id string) (api.TransferSource, error) {
	var out api.TransferSource
	err := c.step(ctx, http.MethodGet, "/v1/transfer/"+esc(id)+"/source", nil, &out)
	return out, err
}

func (c *Client) TransferCheck(ctx context.Context, check api.TransferCheck) (api.TransferReport, error) {
	var out api.TransferReport
	err := c.step(ctx, http.MethodPost, "/v1/transfer/check", check, &out)
	return out, err
}

func (c *Client) TransferPrepare(ctx context.Context, s *server.Server, move string) error {
	return c.step(ctx, http.MethodPost, transferPath(s.ID, "/prepare", move), s, nil)
}

func (c *Client) TransferLock(ctx context.Context, id string, mv server.Move) (*server.Server, error) {
	var s server.Server
	if err := c.step(ctx, http.MethodPost, "/v1/transfer/"+esc(id)+"/lock", mv, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

func (c *Client) TransferUnlock(ctx context.Context, id, move string, start bool) error {
	return c.step(ctx, http.MethodPost, transferPath(id, "/unlock", move)+"&"+flag("start", start), nil, nil)
}

func (c *Client) TransferMoved(ctx context.Context, id, move string) error {
	return c.step(ctx, http.MethodPost, transferPath(id, "/moved", move), nil, nil)
}

func (c *Client) TransferExport(ctx context.Context, id, move, part string, w io.Writer) error {
	return c.download(ctx, transferPath(id, "/export", move)+"&"+q("part", part), w)
}

// TransferImport sends r until its end. It never closes r, and may still be waiting in r.Read when it returns early.
func (c *Client) TransferImport(ctx context.Context, id, move, part string, r io.Reader) error {
	body := &sender{r: r}
	sent := make(chan error, 1)
	go func() {
		sent <- c.upload(ctx, http.MethodPut, transferPath(id, "/import", move)+"&"+q("part", part), body, nil)
	}()
	var err error
	select {
	case err = <-sent:
	case <-ctx.Done(): // the connection is closed, but net/http waits for r before it returns
		return ctx.Err()
	}
	switch end := body.end(); {
	case end != nil && end != io.EOF:
		return end // the cause; err is what became of it
	case err == nil && end == nil:
		return errors.New("the agent confirmed the import before it had all data")
	}
	return err
}

// sender is a request body that remembers how its reader ended. A failure breaks the request off, so the agent never
// takes it for the end of the data.
type sender struct {
	r   io.Reader
	mu  sync.Mutex // the transport may still read after it has returned a response
	err error
}

func (s *sender) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if err != nil {
		s.mu.Lock()
		s.err = err
		s.mu.Unlock()
	}
	return n, err
}

func (s *sender) end() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func (c *Client) TransferDigest(ctx context.Context, id, move, part string) (string, error) {
	var out struct{ SHA256 string }
	err := c.step(ctx, http.MethodGet, transferPath(id, "/digest", move)+"&"+q("part", part), nil, &out)
	return out.SHA256, err
}

func (c *Client) TransferCommit(ctx context.Context, s *server.Server, move string) error {
	return c.step(ctx, http.MethodPost, transferPath(s.ID, "/commit", move), s, nil)
}

// TransferStart reports ran=false only if the agent said so. Without a clear answer the server may be running.
func (c *Client) TransferStart(ctx context.Context, id, move string) (bool, error) {
	out := api.TransferStarted{Ran: true}
	if err := c.step(ctx, http.MethodPost, transferPath(id, "/start", move), nil, &out); err != nil {
		return true, err
	}
	if out.Error != nil {
		return out.Ran, wireError(*out.Error)
	}
	return out.Ran, nil
}

func (c *Client) TransferFinish(ctx context.Context, id, move string) error {
	return c.step(ctx, http.MethodPost, transferPath(id, "/finish", move), nil, nil)
}

func (c *Client) TransferAbort(ctx context.Context, id, move string) error {
	return c.step(ctx, http.MethodPost, transferPath(id, "/abort", move), nil, nil)
}

func (c *Client) TransferDelete(ctx context.Context, id, move string) error {
	return c.step(ctx, http.MethodDelete, transferPath(id, "", move), nil, nil)
}
