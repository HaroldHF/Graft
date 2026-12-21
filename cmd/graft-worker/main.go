// Command graft-worker runs the Graft job consumer and isolated Docker sandbox orchestrator.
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
	"strings"
	"syscall"
	"time"

	"github.com/HaroldHF/Graft/internal/agent"
	"github.com/HaroldHF/Graft/internal/ast"
	"github.com/HaroldHF/Graft/internal/buildinfo"
	"github.com/HaroldHF/Graft/internal/config"
	"github.com/HaroldHF/Graft/internal/githubauth"
	"github.com/HaroldHF/Graft/internal/hostgit"
	"github.com/HaroldHF/Graft/internal/llm"
	"github.com/HaroldHF/Graft/internal/queue"
	"github.com/HaroldHF/Graft/internal/sandbox"
	"github.com/HaroldHF/Graft/internal/store"
)

const defaultStartupTimeout = 30 * time.Second

type workerStore interface {
	store.JobExecutionStore
	Close()
}

type workerQueue interface {
	queue.Consumer
	Close() error
}

type runtimeDeps struct {
	openStore       func(ctx context.Context, dsn config.DSN) (workerStore, error)
	openQueue       func(ctx context.Context, cfg config.RedisConfig) (workerQueue, error)
	newTokenManager func(cfg config.GitHubAppConfig, logger *slog.Logger) (githubauth.TokenManager, error)
	newHostGit      func(tm githubauth.TokenManager) hostgit.WorkspaceManager
	newSandbox      func(cfg config.SandboxConfig) (sandbox.SandboxManager, error)
	newAST          func() (ast.ASTIndexer, error)
	newLLM          func(cfg config.LLMConfig, logger *slog.Logger) (llm.LLMClient, error)
	newGitHubClient func(tm githubauth.TokenManager) (agent.GitHubClient, error)
	consumerName    string
	startupTimeout  time.Duration
	onReady         func(consumer string)
}

func defaultRuntimeDeps() runtimeDeps {
	return runtimeDeps{
		openStore: func(ctx context.Context, dsn config.DSN) (workerStore, error) {
			return store.Open(ctx, dsn)
		},
		openQueue: func(ctx context.Context, cfg config.RedisConfig) (workerQueue, error) {
			return queue.Open(ctx, cfg)
		},
		newTokenManager: func(cfg config.GitHubAppConfig, logger *slog.Logger) (githubauth.TokenManager, error) {
			return githubauth.New(cfg, githubauth.WithLogger(logger))
		},
		newHostGit: func(tm githubauth.TokenManager) hostgit.WorkspaceManager {
			return hostgit.NewManager(hostgit.WithTokenManager(tm))
		},
		newSandbox: func(cfg config.SandboxConfig) (sandbox.SandboxManager, error) {
			return sandbox.NewManager(cfg)
		},
		newAST: func() (ast.ASTIndexer, error) {
			return ast.NewIndexer(ast.DefaultConfig())
		},
		newLLM: func(cfg config.LLMConfig, logger *slog.Logger) (llm.LLMClient, error) {
			return llm.NewClient(cfg, llm.WithLogger(logger))
		},
		newGitHubClient: func(tm githubauth.TokenManager) (agent.GitHubClient, error) {
			return agent.NewGitHubClient(tm)
		},
		startupTimeout: defaultStartupTimeout,
	}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Args[1:], os.LookupEnv, os.Stdout); err != nil {
		slog.Error("graft-worker exited with error", "err", err)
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

	fs := flag.NewFlagSet("graft-worker", flag.ContinueOnError)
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
		if _, err := fmt.Fprintln(stdout, buildinfo.Summary("graft-worker")); err != nil {
			return fmt.Errorf("write version: %w", err)
		}
		return nil
	}

	if err := ctx.Err(); err != nil {
		return fmt.Errorf("context canceled before startup: %w", err)
	}

	cfg, err := config.LoadWorkerFrom(lookup)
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

	q, err := deps.openQueue(startupCtx, cfg.Redis)
	if err != nil {
		return fmt.Errorf("open queue: %w", err)
	}
	defer func() {
		if closeErr := q.Close(); closeErr != nil {
			logger.Warn("failed to close redis queue", "err", closeErr)
		}
	}()

	tm, err := deps.newTokenManager(cfg.GitHub, logger)
	if err != nil {
		return fmt.Errorf("create github token manager: %w", err)
	}

	gitMgr := deps.newHostGit(tm)

	sbxMgr, err := deps.newSandbox(cfg.Sandbox)
	if err != nil {
		return fmt.Errorf("create sandbox manager: %w", err)
	}
	defer func() {
		if closeErr := sbxMgr.Close(); closeErr != nil {
			logger.Warn("failed to close sandbox manager", "err", closeErr)
		}
	}()

	astIdx, err := deps.newAST()
	if err != nil {
		return fmt.Errorf("create AST indexer: %w", err)
	}

	llmClient, err := deps.newLLM(cfg.LLM, logger)
	if err != nil {
		return fmt.Errorf("create LLM client: %w", err)
	}

	if preflight, ok := llmClient.(llm.PreflightChecker); ok {
		if res, pfErr := preflight.Preflight(startupCtx); pfErr != nil {
			logger.WarnContext(startupCtx, "startup llm preflight check failed", "err", pfErr)
		} else if res.SlotSubdivided {
			logger.WarnContext(startupCtx, "ollama context slot subdivision detected at startup",
				"model", res.Model,
				"expected_num_ctx", res.ExpectedNumCtx,
				"active_context_length", res.ActiveContextLength,
			)
		}
	}

	ghClient, err := deps.newGitHubClient(tm)
	if err != nil {
		return fmt.Errorf("create GitHub REST client: %w", err)
	}

	consumer := deps.consumerName
	if strings.TrimSpace(consumer) == "" {
		consumer = defaultConsumerName()
	}

	runner, err := agent.NewRunner(agent.Config{
		ConsumerName:      consumer,
		HeartbeatInterval: cfg.JobHeartbeatInterval,
		JobMaxTimeout:     cfg.JobMaxTimeout,
		MaxRetries:        cfg.Sandbox.MaxRetries,
	}, agent.Dependencies{
		Store:   st,
		Queue:   q,
		Git:     agent.WrapHostGit(gitMgr),
		Sandbox: sbxMgr,
		AST:     astIdx,
		LLM:     llmClient,
		GitHub:  ghClient,
		Logger:  logger,
	})
	if err != nil {
		return fmt.Errorf("create agent runner: %w", err)
	}

	cancelStartup()

	logger.Info("graft-worker started",
		"consumer", consumer,
		"config", cfg,
	)
	if deps.onReady != nil {
		deps.onReady(consumer)
	}

	if err := runner.Run(ctx); err != nil {
		return fmt.Errorf("run worker loop: %w", err)
	}

	logger.Info("graft-worker stopped cleanly", "consumer", consumer)
	return nil
}

func fillDefaultDeps(deps runtimeDeps) runtimeDeps {
	defaults := defaultRuntimeDeps()
	if deps.openStore == nil {
		deps.openStore = defaults.openStore
	}
	if deps.openQueue == nil {
		deps.openQueue = defaults.openQueue
	}
	if deps.newTokenManager == nil {
		deps.newTokenManager = defaults.newTokenManager
	}
	if deps.newHostGit == nil {
		deps.newHostGit = defaults.newHostGit
	}
	if deps.newSandbox == nil {
		deps.newSandbox = defaults.newSandbox
	}
	if deps.newAST == nil {
		deps.newAST = defaults.newAST
	}
	if deps.newLLM == nil {
		deps.newLLM = defaults.newLLM
	}
	if deps.newGitHubClient == nil {
		deps.newGitHubClient = defaults.newGitHubClient
	}
	if deps.startupTimeout <= 0 {
		deps.startupTimeout = defaults.startupTimeout
	}
	return deps
}

func defaultConsumerName() string {
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		host = "unknown"
	}
	return fmt.Sprintf("graft-worker-%s-%d", strings.TrimSpace(host), os.Getpid())
}
