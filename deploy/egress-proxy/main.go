// Command egress-proxy is the allowlisting HTTP(S) forward proxy that MuniBot
// runs as the only route out of a worker sandbox's internal Docker network.
// See internal/sandbox/egress and docs/operations.md (Sandbox egress).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/muniperez/munibot/internal/sandbox/egress"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "egress-proxy:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("egress-proxy", flag.ContinueOnError)
	listen := fs.String("listen", ":3128", "listen address")
	allow := fs.String("allow", "", "comma-separated allowlist: host, *.domain, optionally :port (default port 443)")
	allowPrivate := fs.Bool("allow-private", false, "permit destinations that resolve to non-public addresses (tests only)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var entries []string
	for e := range strings.SplitSeq(*allow, ",") {
		if e = strings.TrimSpace(e); e != "" {
			entries = append(entries, e)
		}
	}
	list, err := egress.ParseAllowlist(entries)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	srv := &http.Server{
		Addr:              *listen,
		Handler:           egress.New(egress.Options{Allow: list, AllowPrivate: *allowPrivate, Logger: log}),
		ReadHeaderTimeout: 30 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	log.Info("egress proxy listening", "addr", *listen, "allowed_hosts", list.Entries(), "allow_private", *allowPrivate)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
