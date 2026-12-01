package acp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"sync/atomic"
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
		if trimmed[0] != '{' || !json.Valid(trimmed) || !validEnvelope(trimmed) {
			return nil, f.fail()
		}
		return append(trimmed, '\n'), nil
	}
}

// validEnvelope rejects responses without exactly one of a result object or
// an error object. The SDK decodes a missing or null result into a zero value
// with no error, which would let a peer acknowledge a request it never
// performed. Every ACP request answers with an object.
func validEnvelope(line []byte) bool {
	var m struct {
		ID     json.RawMessage `json:"id"`
		Method json.RawMessage `json:"method"`
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if json.Unmarshal(line, &m) != nil {
		return false
	}
	if len(m.Method) > 0 {
		return true
	}
	if len(m.ID) == 0 {
		return false
	}
	object := func(raw json.RawMessage) bool {
		raw = bytes.TrimSpace(raw)
		return len(raw) > 0 && raw[0] == '{'
	}
	return object(m.Result) != object(m.Error)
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

// trackedWriter records whether any write to the agent failed, so a reply
// the agent may never have received cannot be reported as delivered. A write
// that fails after ctx ended is a consequence of cancellation, not a failure
// that preceded it, so only earlier failures are recorded.
type trackedWriter struct {
	w      io.WriteCloser
	ctx    context.Context
	failed atomic.Bool
}

func (t *trackedWriter) Write(b []byte) (int, error) {
	n, err := t.w.Write(b)
	if err != nil && t.ctx.Err() == nil {
		t.failed.Store(true)
	}
	return n, err
}

func (t *trackedWriter) Close() error { return t.w.Close() }

// conn owns one CLI process and its ACP client connection.
type conn struct {
	proc       workers.Process
	stdin      *trackedWriter
	framed     *framedReader
	client     *client
	sdk        *acpsdk.ClientSideConnection
	stderrDone chan struct{}
	ctx        context.Context
	cancel     context.CancelFunc
	teardown   time.Duration

	terminateOnce sync.Once
	shutdownOnce  sync.Once
	reaped        chan struct{}
	uncertain     atomic.Bool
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
	c := &conn{
		proc: proc, stdin: &trackedWriter{w: proc.Stdin(), ctx: procCtx}, client: &client{}, stderrDone: make(chan struct{}),
		ctx: procCtx, cancel: cancel, teardown: w.cfg.TeardownTimeout, reaped: make(chan struct{}),
	}
	c.framed = newFramedReader(proc.Stdout(), w.cfg.MaxMessageBytes)
	c.sdk = acpsdk.NewClientSideConnection(c.client, c.stdin, c.framed)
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

// terminate kills the process, force-closes every pipe so pending ACP calls
// return even if a surviving descendant still holds stdout, and starts
// bounded reaping. It is idempotent and never blocks.
func (c *conn) terminate() {
	c.terminateOnce.Do(func() {
		_ = c.proc.Kill()
		_ = c.stdin.Close()
		_ = c.proc.Stdout().Close()
		_ = c.proc.Stderr().Close()
		// Ends any in-flight request and, for the local launcher, signals the
		// whole process group.
		c.cancel()
		go c.reap()
	})
}

func (c *conn) reap() {
	defer close(c.reaped)
	released := make(chan struct{})
	go func() {
		<-c.sdk.Done()
		<-c.stderrDone
		close(released)
	}()
	timer := time.NewTimer(c.teardown)
	defer timer.Stop()
	select {
	case <-released:
	case <-timer.C:
		c.uncertain.Store(true)
	}
	waited := make(chan struct{})
	go func() {
		_ = c.proc.Wait()
		close(waited)
	}()
	timer.Reset(c.teardown)
	select {
	case <-waited:
	case <-timer.C:
		_ = c.proc.Kill()
		c.uncertain.Store(true)
	}
}

// shutdown closes stdin, lets the agent exit within grace, then terminates
// the process and waits for bounded reaping. It is idempotent.
func (c *conn) shutdown(grace time.Duration) {
	c.shutdownOnce.Do(func() {
		_ = c.stdin.Close()
		if grace > 0 {
			timer := time.NewTimer(grace)
			select {
			case <-c.sdk.Done():
			case <-timer.C:
			}
			timer.Stop()
		}
		c.terminate()
	})
	<-c.reaped
}
