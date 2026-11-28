package migrationdata

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
)

// Execer is the part of an SSH runner this package needs. The real runner satisfies it; tests pass a fake.
type Execer interface {
	Exec(cmd string) (stdout, stderr string, exitCode int, err error)
	PipeCommand(cmd string, in io.Reader, out io.Writer) error
}

// Stream runs srcCmd on src and feeds its stdout straight into dstCmd on dst through an in-memory pipe. Nothing lands on
// the Pantau server's disk. progress receives the bytes moved so far. Cancelling ctx closes the pipe on both sides.
// It returns the bytes moved and the errors of both ends, joined.
func Stream(ctx context.Context, src, dst Execer, srcCmd, dstCmd string, progress func(n int64)) (int64, error) {
	pr, pw := io.Pipe()
	var moved atomic.Int64
	cw := &countingWriter{w: pw, onWrite: func(n int) {
		total := moved.Add(int64(n))
		if progress != nil {
			progress(total)
		}
	}}

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			pw.CloseWithError(ctx.Err())
			pr.CloseWithError(ctx.Err())
		case <-done:
		}
	}()

	srcErrCh := make(chan error, 1)
	go func() {
		err := src.PipeCommand(srcCmd, nil, cw)
		pw.CloseWithError(err) // a failed dump reaches the restore as a read error, so the restore stops too
		srcErrCh <- err
	}()

	dstErr := dst.PipeCommand(dstCmd, pr, nil)
	pr.CloseWithError(dstErr) // a failed restore stops the dump writing into a closed pipe
	srcErr := <-srcErrCh
	return moved.Load(), errors.Join(srcErr, dstErr)
}

type countingWriter struct {
	w       io.Writer
	onWrite func(n int)
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	if n > 0 && c.onWrite != nil {
		c.onWrite(n)
	}
	return n, err
}

// scrubSecrets replaces every occurrence of a secret in s, so an error or a log line never carries a password.
func scrubSecrets(s string, secrets ...string) string {
	for _, sec := range secrets {
		if sec != "" {
			s = strings.ReplaceAll(s, sec, "[REDACTED]")
		}
	}
	return s
}
