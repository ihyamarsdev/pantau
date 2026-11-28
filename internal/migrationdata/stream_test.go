package migrationdata

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
)

// fakeHost stands in for an SSH runner: Exec answers from a function, PipeCommand writes pipeOut or records its input.
type fakeHost struct {
	mu       sync.Mutex
	respond  func(cmd string) (out string, code int)
	pipeOut  string // written to the out writer when a command pipes output
	pipeFail error  // returned after pipeOut is written
	received bytes.Buffer
	cmds     []string
	written  []string // stdin content of credential writes ("umask 077; cat > ..."), kept apart from data
}

func (f *fakeHost) Exec(cmd string) (string, string, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cmds = append(f.cmds, cmd)
	if f.respond == nil {
		return "", "", 0, nil
	}
	out, code := f.respond(cmd)
	return out, "", code, nil
}

func (f *fakeHost) PipeCommand(cmd string, in io.Reader, out io.Writer) error {
	f.mu.Lock()
	f.cmds = append(f.cmds, cmd)
	f.mu.Unlock()
	if out != nil {
		if _, err := io.WriteString(out, f.pipeOut); err != nil {
			return err
		}
		return f.pipeFail
	}
	if in != nil {
		b, err := io.ReadAll(in)
		f.mu.Lock()
		if strings.HasPrefix(cmd, "umask 077; cat >") {
			f.written = append(f.written, string(b))
		} else {
			f.received.Write(b)
		}
		f.mu.Unlock()
		return err
	}
	return nil
}

func TestStreamMovesBytesWithoutDisk(t *testing.T) {
	t.Parallel()
	payload := strings.Repeat("0123456789", 5000) // 50 000 bytes: more than one write
	src := &fakeHost{pipeOut: payload}
	dst := &fakeHost{}
	var seen int64
	n, err := Stream(context.Background(), src, dst, "dump", "restore", func(k int64) { seen = k })
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if n != int64(len(payload)) || seen != n {
		t.Fatalf("moved %d (progress %d), want %d", n, seen, len(payload))
	}
	if dst.received.String() != payload {
		t.Fatal("the target did not receive the exact bytes")
	}
}

func TestStreamSurfacesErrorsOfEitherSide(t *testing.T) {
	t.Parallel()
	boom := errors.New("dump failed")
	tests := []struct {
		name    string
		src     *fakeHost
		wantErr string
	}{
		{name: "source dump fails midway", src: &fakeHost{pipeOut: "partial", pipeFail: boom}, wantErr: "dump failed"},
		{name: "source succeeds and target reads fine", src: &fakeHost{pipeOut: "ok"}, wantErr: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := Stream(context.Background(), tt.src, &fakeHost{}, "dump", "restore", nil)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

// A cancelled context closes both ends, so a stuck copy cannot hang the request forever.
func TestStreamStopsOnCancel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	blocking := &blockingWriterHost{}
	done := make(chan error, 1)
	go func() {
		_, err := Stream(ctx, blocking, &fakeHost{}, "dump", "restore", nil)
		done <- err
	}()
	if err := <-done; err == nil {
		t.Fatal("a cancelled stream must report an error")
	}
}

// blockingWriterHost writes forever until the pipe is closed by the cancel.
type blockingWriterHost struct{}

func (blockingWriterHost) Exec(string) (string, string, int, error) { return "", "", 0, nil }
func (blockingWriterHost) PipeCommand(_ string, _ io.Reader, out io.Writer) error {
	chunk := []byte(strings.Repeat("x", 4096))
	for {
		if _, err := out.Write(chunk); err != nil {
			return err
		}
	}
}
