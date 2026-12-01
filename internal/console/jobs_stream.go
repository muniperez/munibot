package console

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/muniperez/munibot/internal/domain"
)

func (m *jobsModule) stream(w http.ResponseWriter, req *http.Request) {
	t, err := jobsScope(req)
	if err != nil {
		jobsError(w, req, err)
		return
	}
	// EventSource reconnects through the authorization middleware.
	ctx, cancel := context.WithTimeout(req.Context(), time.Minute)
	defer cancel()
	version, err := m.version(ctx, t)
	if err != nil {
		jobsError(w, req, err)
		return
	}
	rc := http.NewResponseController(w)
	setDeadline := func(deadline time.Time) error {
		err := rc.SetWriteDeadline(deadline)
		if errors.Is(err, http.ErrNotSupported) {
			return nil
		}
		return err
	}
	if req.Method != http.MethodHead {
		if err := setDeadline(time.Time{}); err != nil {
			jobsError(w, req, fmt.Errorf("clear jobs stream write deadline: %w", err))
			return
		}
		if err := rc.SetReadDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
			jobsError(w, req, fmt.Errorf("clear jobs stream read deadline: %w", err))
			return
		}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	if req.Method == http.MethodHead {
		return
	}
	send := func(message string) bool {
		if ctx.Err() != nil {
			return false
		}
		// Once the server deadline is cleared, bound each flush separately so
		// an unread connection cannot block a stream indefinitely.
		if err := setDeadline(time.Now().Add(5 * time.Second)); err != nil {
			return false
		}
		_, err := io.WriteString(w, message)
		return err == nil && rc.Flush() == nil && setDeadline(time.Time{}) == nil
	}
	const update = "event: jobs-update\ndata: refresh\n\n"
	// The initial event covers changes between rendering the page and opening the stream.
	if !send(update) {
		return
	}
	poll := time.NewTicker(m.pollEvery)
	defer poll.Stop()
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-heartbeat.C:
			if !send(": keepalive\n\n") {
				return
			}
		case <-poll.C:
			current, err := m.version(ctx, t)
			if err != nil {
				if ctx.Err() == nil && !errors.Is(err, domain.ErrNotFound) {
					slog.WarnContext(ctx, "console jobs stream read failed", "route", req.Pattern, "error_code", domain.CodeOf(err))
				}
				return
			}
			if current != version {
				if !send(update) {
					return
				}
				version = current
			}
		}
	}
}

// version tracks only the records displayed by this page. The SSE message
// supplies no job data; htmx reloads a separately authorized HTML fragment.
func (m *jobsModule) version(ctx context.Context, t jobsTarget) (string, error) {
	h := sha256.New()
	if t.job.IsZero() {
		jobs, err := m.list(ctx, t.workspace)
		if err != nil {
			return "", err
		}
		for _, j := range jobs {
			fmt.Fprintf(h, "%s:%d\n", j.ID, j.Version)
		}
	} else {
		j, err := m.job(ctx, t)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%s:%d:%d\n", j.ID, j.Version, j.EventSeq)
		if t.run.IsZero() {
			runs, err := m.runs(ctx, t)
			if err != nil {
				return "", err
			}
			for _, run := range runs {
				fmt.Fprintf(h, "%s:%d:%d\n", run.ID, run.Version, run.LastEventSeq)
			}
		} else {
			run, err := m.run(ctx, t)
			if err != nil {
				return "", err
			}
			fmt.Fprintf(h, "%s:%d:%d\n", run.ID, run.Version, run.LastEventSeq)
		}
	}
	return string(h.Sum(nil)), nil
}
