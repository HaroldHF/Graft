// Command graft-api runs the Graft Control Plane HTTP API and background reaper.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/HaroldHF/Graft/internal/buildinfo"
	"github.com/HaroldHF/Graft/internal/config"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Args[1:], os.LookupEnv, os.Stdout); err != nil {
		slog.Error("graft-api exited with error", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, lookup config.LookupFunc, stdout io.Writer) error {
	if ctx == nil {
		return errors.New("nil context")
	}
	if stdout == nil {
		stdout = io.Discard
	}

	fs := flag.NewFlagSet("graft-api", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	showVersion := fs.Bool("version", false, "print build version and exit")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fs.SetOutput(stdout)
			fs.Usage()
			return nil
		}
		return fmt.Errorf("parse flags: %w", err)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}

	if *showVersion {
		if _, err := fmt.Fprintln(stdout, buildinfo.Summary("graft-api")); err != nil {
			return fmt.Errorf("write version: %w", err)
		}
		return nil
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("context canceled before startup: %w", err)
	}

	cfg, err := config.LoadAPIFrom(lookup)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	logger := cfg.NewLogger(stdout)
	logger.Info("graft-api bootstrap ready (Phase 1 HTTP server pending)", "config", cfg)
	return nil
}
