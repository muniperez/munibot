package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"time"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/muniperez/munibot/internal/workers"
)

// framedReader validates the agent's stdout before the SDK decodes it. The SDK
// skips (and logs verbatim) malformed lines; the adapter instead treats an
// oversized or non-JSON-object line as a protocol violation and ends the
// stream so the connection closes with a typed OutputProtocolInvalid error.
type framedReader struct {
	r   *bufio.Reader
	max int
	buf []byte

	mu        sync.Mutex
	violation bool
}

func newFramedReader(r io.Reader, max int) *framedReader {
	return &framedReader{r: bufio.NewReader(r), max: max}
}

func (f *framedReader) Read(p []byte) (int, error) {
	for len(f.buf) == 0 {
		line, err := f.readLine()
		if len(line) > 0 {
			f.buf = line
			break
		}
		if err != nil {
			return 0, err
		}
	}
	n := copy(p, f.buf)
	f.buf = f.buf[n:]
	return n, nil
}

// readLine returns one validated line including its newline, or an error.
func (f *framedReader) readLine() ([]byte, error) {
	var line []byte
	for {
		chunk, err := f.r.ReadSlice('\n')
		if len(line)+len(chunk) > f.max+1 {
			return nil, f.fail()
		}
		line = append(line, chunk...)
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil && len(bytes.TrimSpace(line)) == 0 {
			return nil, err
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			return nil, nil
		}
		if trimmed[0] != '{' || !json.Valid(trimmed) {
			return nil, f.fail()
		}
		return append(trimmed, '\n'), nil
	}
}

func (f *framedReader) fail() error {
	f.mu.Lock()
	f.violation = true
	f.mu.Unlock()
	return io.EOF
}

func (f *framedReader) violated() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.violation
}

// conn owns one CLI process and its ACP client connection.
type conn struct {
	proc       workers.Process
	framed     *framedReader
	client     *client
	sdk        *acpsdk.ClientSideConnection
	stderrDone chan struct{}
	ctx        context.Context
	cancel     context.CancelFunc

	shutdownOnce sync.Once
}

func (w *Worker) dial(procCtx context.Context, cancel context.CancelFunc, dir string, args, env []string) (*conn, error) {
	proc, err := w.cfg.Launcher.Start(procCtx, workers.LaunchRequest{
		Executable: w.cfg.Executable, Args: args, WorkingDir: dir, EnvAllowlist: env,
	})
	if err != nil {
		cancel()
		var typed *workers.Error
		if errors.As(err, &typed) {
			return nil, w.retag(typed)
		}
		return nil, w.failure(workers.ErrProviderUnavailable, "launch ACP CLI", err)
	}
	c := &conn{proc: proc, client: &client{}, stderrDone: make(chan struct{}), ctx: procCtx, cancel: cancel}
	c.framed = newFramedReader(proc.Stdout(), w.cfg.MaxMessageBytes)
	c.sdk = acpsdk.NewClientSideConnection(c.client, proc.Stdin(), c.framed)
	// The SDK logs raw peer messages; provider output may contain secrets.
	c.sdk.SetLogger(slogDiscard)
	go func() {
		defer close(c.stderrDone)
		// Provider stderr is untrusted and may contain secrets; never retain it.
		_, _ = io.Copy(io.Discard, proc.Stderr())
	}()
	return c, nil
}

func (c *conn) disconnected() bool {
	select {
	case <-c.sdk.Done():
		return true
	default:
		return false
	}
}

// shutdown closes stdin, lets the agent exit within grace, then kills the
// process, unblocks the readers and reaps it. It is idempotent.
func (c *conn) shutdown(grace time.Duration) {
	c.shutdownOnce.Do(func() {
		_ = c.proc.Stdin().Close()
		if grace > 0 {
			timer := time.NewTimer(grace)
			select {
			case <-c.sdk.Done():
			case <-timer.C:
			}
			timer.Stop()
		}
		_ = c.proc.Kill()
		// Descendants may still hold the pipes open after the kill.
		_ = c.proc.Stdout().Close()
		_ = c.proc.Stderr().Close()
		<-c.sdk.Done()
		<-c.stderrDone
		_ = c.proc.Wait()
		c.cancel()
	})
}
