package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/muniperez/munibot/internal/workers"
)

func verifyPrompt(ctx context.Context, launcher homeLauncher) (workers.Support, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	p, err := launcher.Start(ctx, workers.LaunchRequest{
		Executable: launcher.executable, WorkingDir: launcher.home, EnvAllowlist: []string{"PATH"},
		Args: []string{"--approval-mode", "default", "--output-format", "json", "-p",
			"Respond with exactly MUNIBOT_AUTH_OK. Do not use any tools."},
	})
	if err != nil {
		return workers.Unknown, errors.New("Gemini sign-in probe could not start")
	}
	_ = p.Stdin().Close()
	stdout, stderr := p.Stdout(), p.Stderr()
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		_, _ = io.Copy(io.Discard, stderr)
	}()
	stdoutDone := make(chan struct{})
	const maxOutput = 64 << 10
	var out []byte
	var readErr error
	go func() {
		defer close(stdoutDone)
		out, readErr = io.ReadAll(io.LimitReader(stdout, maxOutput+1))
		_, _ = io.Copy(io.Discard, stdout)
		<-stderrDone
	}()
	select {
	case <-stdoutDone:
	case <-ctx.Done():
		_ = p.Kill()
		_ = stdout.Close()
		_ = stderr.Close()
		<-stdoutDone
	}
	waitErr := p.Wait()
	if err := ctx.Err(); err != nil {
		return workers.Unknown, err
	}
	if readErr != nil || waitErr != nil {
		return workers.Unknown, errors.New("Gemini sign-in probe did not exit successfully")
	}
	var result struct {
		Response string          `json:"response"`
		Error    json.RawMessage `json:"error"`
	}
	if len(out) > maxOutput || json.Unmarshal(out, &result) != nil {
		return workers.Unknown, errors.New("Gemini sign-in probe returned invalid output")
	}
	if strings.TrimSpace(result.Response) != "MUNIBOT_AUTH_OK" ||
		(len(result.Error) != 0 && string(result.Error) != "null") {
		return workers.Unknown, nil
	}
	return workers.Supported, nil
}
