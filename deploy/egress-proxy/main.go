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
	"net"
	"net/http"
	"net/netip"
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
	allowPrivate := fs.Bool("allow-private", false, "permit destinations in private ranges (tests only); loopback, link-local and --deny stay refused")
	deny := fs.String("deny", "", "comma-separated extra refused destination IPs or CIDRs, such as Docker gateways")
	probe := fs.String("probe", "", "connect to this host:port and exit 0 on success (readiness check)")
	probeTimeout := fs.Duration("probe-timeout", 2*time.Second, "keep retrying --probe until this deadline")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *probe != "" {
		return probeAddr(*probe, *probeTimeout)
	}
	var denied []netip.Prefix
	for e := range strings.SplitSeq(*deny, ",") {
		if e = strings.TrimSpace(e); e == "" {
			continue
		}
		p, err := netip.ParsePrefix(e)
		if err != nil {
			a, aerr := netip.ParseAddr(e)
			if aerr != nil {
				return fmt.Errorf("invalid --deny entry %q", e)
			}
			p = netip.PrefixFrom(a, a.BitLen())
		}
		denied = append(denied, p.Masked())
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
		Handler:           egress.New(egress.Options{Allow: list, AllowPrivate: *allowPrivate, Deny: denied, Logger: log}),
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
	log.Info("egress proxy listening", "addr", *listen, "allowed_hosts", list.Entries(), "allow_private", *allowPrivate, "deny", denied)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// probeAddr dials addr until it accepts a connection or timeout elapses.
func probeAddr(addr string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			return c.Close()
		}
		if time.Now().After(deadline) {
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
}
