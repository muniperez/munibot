package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// component is one startable part of the daemon. Exactly one of start or run
// is normally set: start returns once the component is running (stop undoes
// it); run blocks until its context is cancelled.
type component struct {
	name  string
	start func(context.Context) error
	run   func(context.Context) error
	stop  func(context.Context) error
}

// supervisor starts components in order and stops them in reverse order.
type supervisor struct {
	log         *slog.Logger
	stopTimeout time.Duration
	// onStop, when set, observes each component as it is stopped (tests).
	onStop func(name string)
}

type running struct {
	c      component
	cancel context.CancelFunc
	done   chan error
}

// Run starts comps, waits for ctx to end or a run component to fail, and then
// stops every started component in reverse order, each bounded by
// stopTimeout.
func (s *supervisor) Run(ctx context.Context, comps []component) error {
	var started []*running
	failed := make(chan error, len(comps))
	var startErr error
	for _, c := range comps {
		if ctx.Err() != nil {
			break
		}
		r := &running{c: c}
		if c.start != nil {
			if err := c.start(ctx); err != nil {
				startErr = fmt.Errorf("start %s: %w", c.name, err)
				break
			}
		}
		if c.run != nil {
			// Detached from ctx so components stop in reverse order, not all
			// at once when ctx is cancelled.
			rctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
			r.cancel, r.done = cancel, make(chan error, 1)
			go func(c component) {
				err := c.run(rctx)
				if rctx.Err() == nil {
					// Unprompted exit: reported once, as the shutdown cause.
					if err == nil {
						err = errors.New("exited")
					}
					failed <- fmt.Errorf("%s: %w", c.name, err)
					err = nil
				}
				r.done <- err
			}(c)
		}
		started = append(started, r)
		s.log.Info("component started", slog.String("component", c.name))
	}
	var cause error = startErr
	if cause == nil {
		select {
		case <-ctx.Done():
			s.log.Info("shutdown requested")
		case cause = <-failed:
			s.log.Error("component failed; shutting down", slog.Any("error", cause))
		}
	}
	return errors.Join(cause, s.stopAll(ctx, started))
}

func (s *supervisor) stopAll(ctx context.Context, started []*running) error {
	var errs []error
	base := context.WithoutCancel(ctx)
	for i := len(started) - 1; i >= 0; i-- {
		r := started[i]
		if s.onStop != nil {
			s.onStop(r.c.name)
		}
		sctx, cancel := context.WithTimeout(base, s.stopTimeout)
		if r.cancel != nil {
			r.cancel()
			select {
			case err := <-r.done:
				if err != nil && !errors.Is(err, context.Canceled) {
					errs = append(errs, fmt.Errorf("stop %s: %w", r.c.name, err))
				}
			case <-sctx.Done():
				errs = append(errs, fmt.Errorf("stop %s: timed out", r.c.name))
			}
		}
		if r.c.stop != nil {
			if err := r.c.stop(sctx); err != nil {
				errs = append(errs, fmt.Errorf("stop %s: %w", r.c.name, err))
			}
		}
		cancel()
		s.log.Info("component stopped", slog.String("component", r.c.name))
	}
	return errors.Join(errs...)
}
