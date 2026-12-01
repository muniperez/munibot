package app

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/muniperez/munibot/internal/console"
)

// healthHandler serves liveness and readiness without authentication or
// detail: readiness failures are logged, never returned.
func healthHandler(ready []console.ReadinessCheck, log *slog.Logger) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		for _, check := range ready {
			if err := check(ctx); err != nil {
				log.Warn("not ready", slog.Any("error", err))
				http.Error(w, "not ready", http.StatusServiceUnavailable)
				return
			}
		}
		_, _ = w.Write([]byte("ready\n"))
	})
	return mux
}

func healthComponent(addr string, ready []console.ReadinessCheck, log *slog.Logger) component {
	srv := &http.Server{Handler: healthHandler(ready, log), ReadHeaderTimeout: 5 * time.Second}
	var l net.Listener
	return component{
		name: "health",
		start: func(ctx context.Context) error {
			var err error
			l, err = (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
			return err
		},
		run: func(ctx context.Context) error {
			go func() {
				<-ctx.Done()
				sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer cancel()
				_ = srv.Shutdown(sctx)
			}()
			if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
				return err
			}
			return nil
		},
	}
}
