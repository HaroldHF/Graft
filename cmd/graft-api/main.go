// Command graft-api runs the Graft Control Plane HTTP API and background reaper.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/HaroldHF/Graft/internal/buildinfo"
	"github.com/HaroldHF/Graft/internal/config"
	"github.com/HaroldHF/Graft/internal/queue"
	"github.com/HaroldHF/Graft/internal/store"
	"github.com/HaroldHF/Graft/internal/webhook"
)

const (
	defaultStartupTimeout  = 30 * time.Second
	defaultShutdownTimeout = 10 * time.Second

	httpReadHeaderTimeout = 5 * time.Second
	httpReadTimeout       = 15 * time.Second
	httpWriteTimeout      = 15 * time.Second
	httpIdleTimeout       = 60 * time.Second
	httpMaxHeaderBytes    = 64 << 10
)

type apiStore interface {
	store.WebhookStore
	store.JobReaperStore
	webhook.HealthPinger
	Migrate(ctx context.Context) error
	Close()
}

type apiQueue interface {
	queue.Enqueuer
	queue.Pinger
	Close() error
}

type runtimeDeps struct {
	openStore       func(ctx context.Context, dsn config.DSN) (apiStore, error)
	openQueue       func(ctx context.Context, cfg config.RedisConfig) (apiQueue, error)
	listen          func(ctx context.Context, network, addr string) (net.Listener, error)
	onReady         func(addr string)
	reaperInterval  time.Duration
	startupTimeout  time.Duration
	shutdownTimeout time.Duration
}

func defaultRuntimeDeps() runtimeDeps {
	return runtimeDeps{
		openStore: func(ctx context.Context, dsn config.DSN) (apiStore, error) {
			return store.Open(ctx, dsn)
		},
		openQueue: func(ctx context.Context, cfg config.RedisConfig) (apiQueue, error) {
			return queue.Open(ctx, cfg)
		},
		listen: func(ctx context.Context, network, addr string) (net.Listener, error) {
			var lc net.ListenConfig
			return lc.Listen(ctx, network, addr)
		},
		startupTimeout:  defaultStartupTimeout,
		shutdownTimeout: defaultShutdownTimeout,
	}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Args[1:], os.LookupEnv, os.Stdout); err != nil {
		slog.Error("graft-api exited with error", "err", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, lookup config.LookupFunc, stdout io.Writer) error {
	return runWithDeps(ctx, args, lookup, stdout, defaultRuntimeDeps())
}

func runWithDeps(ctx context.Context, args []string, lookup config.LookupFunc, stdout io.Writer, deps runtimeDeps) error {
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

	deps = fillDefaultDeps(deps)
	logger := cfg.NewLogger(stdout)

	startupCtx, cancelStartup := context.WithTimeout(ctx, deps.startupTimeout)
	defer cancelStartup()

	st, err := deps.openStore(startupCtx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer st.Close()

	if err := st.Migrate(startupCtx); err != nil {
		return fmt.Errorf("run database migrations: %w", err)
	}

	q, err := deps.openQueue(startupCtx, cfg.Redis)
	if err != nil {
		return fmt.Errorf("open queue: %w", err)
	}
	defer func() {
		if closeErr := q.Close(); closeErr != nil {
			logger.Warn("failed to close redis queue", "err", closeErr)
		}
	}()

	handler, err := webhook.NewHandler(webhook.Dependencies{
		Config:      cfg.Webhook,
		Store:       st,
		Queue:       q,
		DBPinger:    st,
		QueuePinger: q,
		Logger:      logger,
	})
	if err != nil {
		return fmt.Errorf("create webhook handler: %w", err)
	}

	reaper, err := NewStaleJobReaper(st, cfg.JobStaleHeartbeat, cfg.JobMaxTimeout, deps.reaperInterval, logger)
	if err != nil {
		return fmt.Errorf("create stale-job reaper: %w", err)
	}

	ln, err := deps.listen(startupCtx, "tcp", cfg.HTTPAddr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.HTTPAddr, err)
	}
	cancelStartup()

	reqCtx, cancelReqs := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelReqs()

	srv := &http.Server{
		Handler:           handler.Router(),
		ReadHeaderTimeout: httpReadHeaderTimeout,
		ReadTimeout:       httpReadTimeout,
		WriteTimeout:      httpWriteTimeout,
		IdleTimeout:       httpIdleTimeout,
		MaxHeaderBytes:    httpMaxHeaderBytes,
		BaseContext: func(net.Listener) context.Context {
			return reqCtx
		},
	}

	reaperCtx, cancelReaper := context.WithCancel(ctx)
	var reaperWG sync.WaitGroup
	reaperWG.Add(1)
	go func() {
		defer reaperWG.Done()
		reaper.Run(reaperCtx)
	}()

	serveErrCh := make(chan error, 1)
	go func() {
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			serveErrCh <- serveErr
			return
		}
		serveErrCh <- nil
	}()

	logger.Info("graft-api listening",
		"addr", ln.Addr().String(),
		"config", cfg,
	)
	if deps.onReady != nil {
		deps.onReady(ln.Addr().String())
	}

	var runErr error
	select {
	case serveErr := <-serveErrCh:
		cancelReqs()
		_ = srv.Close()
		cancelReaper()
		reaperWG.Wait()
		if serveErr != nil {
			runErr = fmt.Errorf("http server exited: %w", serveErr)
		}
	case <-ctx.Done():
		logger.Info("graft-api shutting down")
		cancelReaper()

		shutdownCtx, cancelShutdown := context.WithTimeout(context.WithoutCancel(ctx), deps.shutdownTimeout)
		defer cancelShutdown()

		if shutdownErr := srv.Shutdown(shutdownCtx); shutdownErr != nil {
			cancelReqs()
			_ = srv.Close()
			runErr = fmt.Errorf("shutdown http server: %w", shutdownErr)
		}
		if serveErr := <-serveErrCh; serveErr != nil && runErr == nil {
			runErr = fmt.Errorf("http server exited during shutdown: %w", serveErr)
		}
		reaperWG.Wait()
	}

	if runErr == nil {
		logger.Info("graft-api stopped cleanly")
	}
	return runErr
}

func fillDefaultDeps(deps runtimeDeps) runtimeDeps {
	defaults := defaultRuntimeDeps()
	if deps.openStore == nil {
		deps.openStore = defaults.openStore
	}
	if deps.openQueue == nil {
		deps.openQueue = defaults.openQueue
	}
	if deps.listen == nil {
		deps.listen = defaults.listen
	}
	if deps.startupTimeout <= 0 {
		deps.startupTimeout = defaults.startupTimeout
	}
	if deps.shutdownTimeout <= 0 {
		deps.shutdownTimeout = defaults.shutdownTimeout
	}
	return deps
}
