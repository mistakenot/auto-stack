// Command fakegithub serves the fake GitHub REST API and its control API on
// one port, for the Docker harness. See ../../README.md.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/mistakenot/auto-watch/internal/testutil/fakegithub"
)

type repoFlags []string

func (r *repoFlags) String() string     { return strings.Join(*r, ",") }
func (r *repoFlags) Set(v string) error { *r = append(*r, v); return nil }

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "fakegithub:", err)
		os.Exit(1)
	}
}

func run() error {
	var repos repoFlags
	addr := flag.String("addr", "127.0.0.1:8080", "address to listen on; use 0.0.0.0:PORT in a container, or :0 for any free port")
	clock := flag.String("clock", "real", "clock mode: real (wall clock) or fixed (starts 2026-01-01T00:00:00Z, moves one second per verb)")
	limit := flag.Int("rate-limit", fakegithub.DefaultRateLimit, "hourly request quota")
	flag.Var(&repos, "repo", "OWNER/NAME to create at start; repeatable")
	flag.Parse()
	if flag.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q; fakegithub takes flags only, see --help", flag.Arg(0))
	}

	opts := []fakegithub.Option{fakegithub.WithRateLimit(*limit)}
	switch *clock {
	case "real":
		opts = append(opts, fakegithub.WithRealClock())
	case "fixed":
	default:
		return fmt.Errorf("--clock %q; use real or fixed", *clock)
	}
	fake := fakegithub.New(opts...)
	for _, spec := range repos {
		owner, name, ok := strings.Cut(spec, "/")
		if !ok {
			return fmt.Errorf("--repo %q; use OWNER/NAME", spec)
		}
		if _, err := fake.CreateRepo(owner, name); err != nil {
			return fmt.Errorf("--repo %q: %w", spec, err)
		}
	}

	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w; pick a free port with --addr", *addr, err)
	}
	// One JSON line on stdout says where it is; everything else is stderr.
	if err := json.NewEncoder(os.Stdout).Encode(map[string]string{
		"addr":    ln.Addr().String(),
		"url":     "http://" + ln.Addr().String(),
		"control": "http://" + ln.Addr().String() + fakegithub.ControlPrefix,
	}); err != nil {
		return fmt.Errorf("write the ready line: %w", err)
	}

	srv := &http.Server{Handler: fake, ReadHeaderTimeout: 10 * time.Second}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	go func() {
		<-ctx.Done()
		fake.Shutdown()
		stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(stop)
	}()
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
