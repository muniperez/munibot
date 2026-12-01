package headless_test

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/muniperez/munibot/internal/workers/contracttest"
)

const (
	fakeFlag   = "--fake-cli"
	fakePrompt = "prompt:do the thing"

	// holdFifoEnv names the FIFO whose EOF releases the pipe-holding descendant.
	holdFifoEnv = "MUNIBOT_FAKE_HOLD_FIFO"
)

// runFakeCLI is a deterministic stand-in for a provider CLI. The test binary
// re-executes itself as the CLI so no real provider, network or credential is
// involved. args are the arguments after fakeFlag.
func runFakeCLI(args []string) int {
	mode, scenario := args[0], contracttest.Scenario(args[1])
	out := json.NewEncoder(os.Stdout)
	emit := func(v map[string]any) { _ = out.Encode(v) }

	if mode == "status" {
		version := "1.2.3"
		if scenario == contracttest.WrongVersion {
			version = "0.1.0"
		}
		emit(map[string]any{"version": version, "authenticated": scenario != contracttest.Unauthenticated})
		return 0
	}

	if scenario == "hold" {
		// A descendant holds the inherited pipes without speaking the protocol.
		// It stays until the test closes the write side of the control FIFO.
		f, err := os.Open(os.Getenv(holdFifoEnv))
		if err != nil {
			fmt.Fprintln(os.Stderr, "open hold fifo:", err)
			return 1
		}
		_, _ = io.Copy(io.Discard, f)
		return 0
	}
	in := bufio.NewReader(os.Stdin)
	prompt, _ := in.ReadString('\n')
	if strings.TrimSpace(prompt) != fakePrompt && scenario != contracttest.InvalidStartup {
		fmt.Println("prompt did not arrive on stdin")
		return 0
	}
	session := func() { emit(map[string]any{"type": "session", "session_id": "sess-1"}) }
	finish := func(outcome string, kind string) {
		r := map[string]any{"type": "result", "outcome": outcome}
		if kind != "" {
			r["error"] = map[string]any{"kind": kind}
		}
		emit(r)
	}

	switch scenario {
	case "descendant":
		// The child leads its own session, so a process-group kill misses it.
		child := exec.Command(os.Args[0], fakeFlag, "run", "hold")
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := child.Start(); err != nil {
			fmt.Fprintln(os.Stderr, "start descendant:", err)
			return 1
		}
		session()
		time.Sleep(time.Minute)
	case "chatty":
		session()
		for range 500 {
			emit(map[string]any{"type": "message", "text": "x"})
		}
		time.Sleep(time.Minute)
	case "blank_flood":
		session()
		fmt.Print(strings.Repeat("\n", 4096))
		time.Sleep(time.Minute)
	case "stderr_flood":
		session()
		fmt.Fprint(os.Stderr, strings.Repeat("e", 4096))
		time.Sleep(time.Minute)
	case "overflow_after_result":
		session()
		finish("success", "")
		for range 50 {
			emit(map[string]any{"type": "message", "text": "late output past the budget"})
		}
	case "unresolved_permission":
		session()
		emit(map[string]any{"type": "permission", "id": "request", "operation": "op", "required": true})
		finish("success", "")
	case "bad_cost":
		session()
		emit(map[string]any{"type": "usage", "input": 1, "unit": "tokens", "cost": "1; drop"})
		finish("success", "")
	case "leaky_error":
		session()
		emit(map[string]any{"type": "result", "outcome": "failed", "error": map[string]any{"kind": "session_failed", "code": "token=" + contracttest.SecretMarker}})
	case contracttest.InvalidStartup:
		fmt.Println("this is not json")
	case "hang":
		time.Sleep(time.Minute)
	case "exit_quota":
		fmt.Fprintln(os.Stderr, "error: usage limit reached for synthetic plan")
		return 3
	case contracttest.InvalidOutput:
		session()
		fmt.Println("{broken")
	case contracttest.Permission, contracttest.ExpiredPermission:
		session()
		p := map[string]any{"type": "permission", "id": "request", "operation": "test-operation", "required": true}
		if scenario == contracttest.ExpiredPermission {
			p["expires_at"] = time.Now().Add(20 * time.Millisecond).UTC().Format(time.RFC3339Nano)
		}
		emit(p)
		line, _ := in.ReadString('\n')
		if strings.Contains(line, `"deny"`) {
			finish("failed", "")
		} else {
			finish("success", "")
		}
	case contracttest.Cancellation, contracttest.SessionDeadline:
		session()
		time.Sleep(time.Minute)
	case contracttest.Resume, "resume_noid":
		if len(args) > 2 && args[2] != "sess-1" {
			fmt.Fprintln(os.Stderr, "error: session not found")
			return 1
		}
		if len(args) > 2 && scenario == "resume_noid" {
			emit(map[string]any{"type": "message", "text": "no session id here"})
			return 0
		}
		session()
		emit(map[string]any{"type": "message", "text": "resumed or started"})
		finish("success", "")
	case contracttest.Signals:
		session()
		emit(map[string]any{"type": "usage", "input": 0, "unit": "tokens"})
		emit(map[string]any{"type": "quota", "remaining": 0, "unit": "requests"})
		finish("incomplete", "quota_exhausted")
	case contracttest.OutputLimit:
		session()
		for range 20 {
			emit(map[string]any{"type": "message", "text": "output exceeds the budget"})
		}
		time.Sleep(time.Minute)
	default:
		session()
		emit(map[string]any{"type": "message", "text": "working"})
		emit(map[string]any{"type": "diagnostic", "message": "note " + contracttest.SecretMarker, "code": "N1"})
		emit(map[string]any{"type": "tool", "name": "edit", "summary": "main.go"})
		emit(map[string]any{"type": "future_type", "x": 1})
		finish("success", "")
	}
	return 0
}
