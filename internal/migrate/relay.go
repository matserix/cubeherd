package migrate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"

	"cubeherd/internal/api"
)

var transferParts = []string{api.PartData, api.PartBackups}

// relay streams one part from the source to the target without storing it and returns the SHA-256 of what the source
// sent. A failure on either side ends both; the first one is returned, not the broken pipe it causes on the other side.
func relay(ctx context.Context, src, dst Node, id, move, part string, count func(n int)) (string, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	pr, pw := io.Pipe()
	// Only a complete export closes the pipe normally. Everything else must reach the target as an error, never as
	// the end of the data.
	stop := context.AfterFunc(ctx, func() {
		pw.CloseWithError(context.Cause(ctx))
		pr.CloseWithError(context.Cause(ctx))
	})
	defer stop()
	h := sha256.New()
	exported := make(chan struct{})
	go func() {
		defer close(exported)
		w := writerFunc(func(p []byte) (int, error) {
			n, err := pw.Write(p)
			h.Write(p[:n])
			count(n)
			return n, err
		})
		if err := src.TransferExport(ctx, id, move, part, w); err != nil {
			cancel(failure{textExport, err})
			return
		}
		pw.Close()
	}()
	// The reader hides Close: an HTTP client would close the pipe before its own error is known here.
	if err := dst.TransferImport(ctx, id, move, part, struct{ io.Reader }{pr}); err != nil {
		cancel(failure{textImport, err})
	} else {
		_, _ = io.Copy(io.Discard, pr) // an archive reader may stop before the padding at the end
	}
	<-exported
	if ctx.Err() != nil {
		return "", context.Cause(ctx)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
