package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/HaroldHF/Graft/internal/ast"
	"github.com/HaroldHF/Graft/internal/llm"
	"github.com/HaroldHF/Graft/internal/mcp"
	"github.com/HaroldHF/Graft/internal/sandbox"
	"github.com/HaroldHF/Graft/internal/store"
)

type loopContext struct {
	job         store.Job
	repo        store.Repository
	ws          GitWorkspace
	sbx         sandbox.Sandbox
	issue       *IssueContext
	workflowRun *WorkflowRunContext
	phase       *store.JobStatus
}

type loopStats struct {
	discoveryTurns int
	patchTurns     int
	testRuns       int
	parseRepairs   int
}

type loopResult struct {
	diff  []byte
	stats loopStats
}

func (r *Runner) runAgentLoop(ctx context.Context, lc *loopContext) (loopResult, error) {
	var stats loopStats

	// Optional Ollama /api/ps preflight audit (NFR-08, T-09).
	if preflight, ok := r.deps.LLM.(llm.PreflightChecker); ok {
		if res, err := preflight.Preflight(ctx); err != nil {
			if ctx.Err() != nil {
				return loopResult{stats: stats}, ctx.Err()
			}
			r.logger.WarnContext(ctx, "llm preflight check failed; continuing with runtime truncation audit",
				"job_id", lc.job.ID,
				"err", err,
			)
		} else if res.SlotSubdivided {
			r.logger.WarnContext(ctx, "ollama context slot subdivision detected",
				"job_id", lc.job.ID,
				"model", res.Model,
				"expected_num_ctx", res.ExpectedNumCtx,
				"active_context_length", res.ActiveContextLength,
			)
		}
	}

	// Build pure-Go AST repository map on Worker Host (FR-06, NFR-05, NFR-06).
	repoIndex, err := r.deps.AST.IndexRepo(ctx, lc.ws.WorkTreePath())
	if err != nil {
		if ctx.Err() != nil {
			return loopResult{stats: stats}, ctx.Err()
		}
		return loopResult{stats: stats}, newPhaseError(store.JobStatusAnalyzing, ErrorCodeAnalyzingFailed, fmt.Sprintf("index repository AST: %v", err), err)
	}

	// For workflow_run triggers, run a baseline test command inside the offline
	// sandbox to capture local failure diagnostics without fetching external ZIP logs.
	var baselineOutput string
	if lc.job.TriggerType == store.TriggerWorkflowRun {
		execRes, execErr := r.runSandboxTests(ctx, lc.sbx, lc.repo.TestCmd)
		if execErr != nil {
			return loopResult{stats: stats}, execErr
		}
		if execRes.ExitCode != 0 {
			baselineOutput = formatSandboxTestOutput(execRes, r.cfg.MaxTestOutputBytes)
		}
	}

	queryText := buildQueryText(lc.issue, lc.workflowRun, baselineOutput)
	repoMap, err := ast.BuildRepoMap(repoIndex, ast.RepoMapRequest{
		TokenBudget: r.cfg.RepoMapTokenBudget,
		QueryText:   queryText,
	})
	if err != nil {
		return loopResult{stats: stats}, newPhaseError(store.JobStatusAnalyzing, ErrorCodeAnalyzingFailed, fmt.Sprintf("build repo map: %v", err), err)
	}
	r.logger.InfoContext(ctx, "ast repository map ready",
		"job_id", lc.job.ID,
		"indexed_files", repoIndex.Stats.IndexedFiles,
		"included_files", repoMap.IncludedFiles,
		"estimated_tokens", repoMap.EstimatedTokens,
	)

	patchBackend, err := newSandboxPatchBackend(lc.ws.WorkTreePath(), lc.sbx, r.deps.GitBinary)
	if err != nil {
		return loopResult{stats: stats}, newPhaseError(store.JobStatusAnalyzing, ErrorCodeAnalyzingFailed, fmt.Sprintf("initialize sandbox patch backend: %v", err), err)
	}
	mcpServer, err := mcp.NewServer(lc.ws.WorkTreePath(), r.deps.AST, mcp.WithPatchBackend(patchBackend))
	if err != nil {
		return loopResult{stats: stats}, newPhaseError(store.JobStatusAnalyzing, ErrorCodeAnalyzingFailed, fmt.Sprintf("initialize MCP server: %v", err), err)
	}

	llmTools, err := mcpToLLMTools(mcpServer.ListTools())
	if err != nil {
		return loopResult{stats: stats}, newPhaseError(store.JobStatusAnalyzing, ErrorCodeAnalyzingFailed, err.Error(), err)
	}

	messages := []llm.Message{
		{
			Role:    llm.RoleSystem,
			Content: buildSystemPrompt(),
		},
		{
			Role: llm.RoleUser,
			Content: buildInitialUserPrompt(taskPromptInput{
				RepoFullName:       lc.repo.FullName,
				TriggerType:        lc.job.TriggerType,
				TestCmd:            lc.repo.TestCmd,
				Issue:              lc.issue,
				WorkflowRun:        lc.workflowRun,
				BaselineTestOutput: baselineOutput,
				RepoMap:            repoMap,
				MaxContextBytes:    r.cfg.MaxIssueContextByte,
			}),
		},
	}

	consecutiveParseRepairs := 0
	matchRetriesInCycle := 0
	testRetries := 0

	for turn := 1; turn <= r.cfg.MaxTotalTurns; turn++ {
		if err := ctx.Err(); err != nil {
			return loopResult{stats: stats}, err
		}

		resp, chatErr := r.deps.LLM.Chat(ctx, llm.ChatRequest{
			Messages: messages,
			Tools:    llmTools,
		})
		if chatErr != nil {
			if ctx.Err() != nil {
				return loopResult{stats: stats}, ctx.Err()
			}
			if errors.Is(chatErr, llm.ErrPromptTruncated) {
				return loopResult{stats: stats}, newPhaseError(*lc.phase, ErrorCodeContextTruncated, chatErr.Error(), chatErr)
			}
			if errors.Is(chatErr, llm.ErrToolCallParse) || errors.Is(chatErr, llm.ErrConcatenatedJSON) {
				if consecutiveParseRepairs < r.cfg.MaxParseRepairs {
					consecutiveParseRepairs++
					stats.parseRepairs++
					r.logger.WarnContext(ctx, "llm tool-call parse failed; scheduling phase-preserving repair turn",
						"job_id", lc.job.ID,
						"turn", turn,
						"phase", string(*lc.phase),
						"repair_attempt", consecutiveParseRepairs,
						"err", chatErr,
					)
					if strings.TrimSpace(resp.Content) != "" {
						messages = append(messages, llm.Message{
							Role:    llm.RoleAssistant,
							Content: RedactAndTruncate(resp.Content, 2048),
						})
					}
					messages = append(messages, llm.Message{
						Role:    llm.RoleUser,
						Content: buildParseRepairPrompt(*lc.phase, chatErr),
					})
					continue
				}
				return loopResult{stats: stats}, newPhaseError(*lc.phase, defaultCodeForPhase(*lc.phase), "malformed tool-call JSON persisted after repair turn", chatErr)
			}
			return loopResult{stats: stats}, newPhaseError(*lc.phase, defaultCodeForPhase(*lc.phase), fmt.Sprintf("llm chat failed: %v", chatErr), chatErr)
		}

		if len(resp.ToolCalls) == 0 {
			if consecutiveParseRepairs < r.cfg.MaxParseRepairs {
				consecutiveParseRepairs++
				stats.parseRepairs++
				if strings.TrimSpace(resp.Content) != "" {
					messages = append(messages, llm.Message{
						Role:    llm.RoleAssistant,
						Content: RedactAndTruncate(resp.Content, 2048),
					})
				}
				messages = append(messages, llm.Message{
					Role:    llm.RoleUser,
					Content: buildParseRepairPrompt(*lc.phase, errors.New("no tool call emitted")),
				})
				continue
			}
			return loopResult{stats: stats}, newPhaseError(*lc.phase, defaultCodeForPhase(*lc.phase), "model stopped without invoking a tool call", ErrNoPatchProduced)
		}

		consecutiveParseRepairs = 0

		// Single-tool-call-per-turn enforcement (FR-09).
		tc := resp.ToolCalls[0]
		if len(resp.ToolCalls) > 1 {
			r.logger.WarnContext(ctx, "llm emitted multiple tool calls in one turn; executing first call only",
				"job_id", lc.job.ID,
				"count", len(resp.ToolCalls),
				"selected_tool", tc.Name,
			)
		}
		if strings.TrimSpace(tc.ID) == "" {
			tc.ID = fmt.Sprintf("call_turn_%d", turn)
		}

		r.logger.InfoContext(ctx, "llm turn completed",
			"job_id", lc.job.ID,
			"turn", turn,
			"phase", string(*lc.phase),
			"tool", tc.Name,
			"tool_source", string(resp.ToolCallSource),
			"sanitized", resp.Sanitized,
			"prompt_tokens", resp.Usage.PromptTokens,
			"completion_tokens", resp.Usage.CompletionTokens,
			"wall_latency", resp.Metrics.WallLatency,
		)

		messages = append(messages, llm.Message{
			Role:      llm.RoleAssistant,
			Content:   resp.Content,
			ToolCalls: []llm.ToolCall{tc},
		})

		isEdit := tc.Name == mcp.ToolSearchReplace || tc.Name == mcp.ToolCreateFile
		if isEdit && *lc.phase == store.JobStatusAnalyzing {
			if err := r.transitionPhase(ctx, lc, store.JobStatusPatching, "job.patching_started", map[string]any{
				"tool": tc.Name,
				"turn": turn,
			}); err != nil {
				return loopResult{stats: stats}, err
			}
		}

		rawEnvelope, err := marshalMCPEnvelope(tc)
		if err != nil {
			return loopResult{stats: stats}, newPhaseError(*lc.phase, defaultCodeForPhase(*lc.phase), fmt.Sprintf("marshal MCP tool call: %v", err), err)
		}

		toolRes, toolErr := mcpServer.CallTool(ctx, rawEnvelope)
		if toolErr != nil {
			if ctx.Err() != nil {
				return loopResult{stats: stats}, ctx.Err()
			}
			if te, ok := errors.AsType[*mcp.ToolError](toolErr); ok {
				r.logger.WarnContext(ctx, "mcp tool call rejected",
					"job_id", lc.job.ID,
					"turn", turn,
					"tool", tc.Name,
					"error_code", string(te.Code),
					"reason", RedactAndTruncate(te.Message, 256),
				)
				if isEdit {
					matchRetriesInCycle++
					if matchRetriesInCycle > r.cfg.MaxMatchRetries {
						return loopResult{stats: stats}, newPhaseError(
							*lc.phase,
							ErrorCodePatchFailed,
							fmt.Sprintf("edit tool %q failed after %d retries (%s): %s", tc.Name, r.cfg.MaxMatchRetries, te.Code, te.Message),
							ErrRetriesExhausted,
						)
					}
				} else if *lc.phase == store.JobStatusAnalyzing {
					stats.discoveryTurns++
					if stats.discoveryTurns >= r.cfg.MaxDiscoveryTurns {
						return loopResult{stats: stats}, newPhaseError(
							store.JobStatusAnalyzing,
							ErrorCodeAnalyzingFailed,
							fmt.Sprintf("discovery turn limit (%d) reached without producing an edit", r.cfg.MaxDiscoveryTurns),
							ErrNoPatchProduced,
						)
					}
				}
				messages = append(messages, llm.Message{
					Role:       llm.RoleTool,
					ToolCallID: tc.ID,
					ToolName:   tc.Name,
					Content:    formatMCPToolError(te),
				})
				continue
			}
			return loopResult{stats: stats}, newPhaseError(*lc.phase, defaultCodeForPhase(*lc.phase), fmt.Sprintf("tool execution failed: %v", toolErr), toolErr)
		}

		messages = append(messages, llm.Message{
			Role:       llm.RoleTool,
			ToolCallID: tc.ID,
			ToolName:   tc.Name,
			Content:    toolRes.Text,
		})
		r.logger.InfoContext(ctx, "mcp tool call succeeded",
			"job_id", lc.job.ID,
			"turn", turn,
			"tool", toolRes.Tool,
			"path", toolRes.Path,
			"bytes_written", toolRes.BytesWritten,
		)

		if !isEdit {
			stats.discoveryTurns++
			if *lc.phase == store.JobStatusAnalyzing && stats.discoveryTurns >= r.cfg.MaxDiscoveryTurns {
				return loopResult{stats: stats}, newPhaseError(
					store.JobStatusAnalyzing,
					ErrorCodeAnalyzingFailed,
					fmt.Sprintf("discovery turn limit (%d) reached without producing an edit", r.cfg.MaxDiscoveryTurns),
					ErrNoPatchProduced,
				)
			}
			continue
		}

		// Validated edit was applied and mirrored into /workspace; run offline tests (FR-08, FR-10).
		stats.patchTurns++
		matchRetriesInCycle = 0

		if err := r.transitionPhase(ctx, lc, store.JobStatusTesting, "job.testing_started", map[string]any{
			"path":          toolRes.Path,
			"bytes_written": toolRes.BytesWritten,
			"test_run":      stats.testRuns + 1,
		}); err != nil {
			return loopResult{stats: stats}, err
		}

		execRes, execErr := r.runSandboxTests(ctx, lc.sbx, lc.repo.TestCmd)
		if execErr != nil {
			return loopResult{stats: stats}, execErr
		}
		stats.testRuns++
		r.logger.InfoContext(ctx, "sandbox tests completed",
			"job_id", lc.job.ID,
			"test_run", stats.testRuns,
			"exit_code", execRes.ExitCode,
			"truncated", execRes.Truncated,
		)

		if execRes.ExitCode == 0 {
			diffBytes, diffErr := r.extractAndValidatePostTestDiff(ctx, lc.ws, lc.sbx, patchBackend.CreatedPaths())
			if diffErr != nil {
				return loopResult{stats: stats}, diffErr
			}
			return loopResult{
				diff:  diffBytes,
				stats: stats,
			}, nil
		}

		redactedOutput := formatSandboxTestOutput(execRes, r.cfg.MaxTestOutputBytes)
		if testRetries >= r.cfg.MaxRetries {
			return loopResult{stats: stats}, newPhaseError(
				store.JobStatusTesting,
				ErrorCodeTestsFailed,
				fmt.Sprintf("tests failed (exit %d) after %d retries:\n%s", execRes.ExitCode, r.cfg.MaxRetries, redactedOutput),
				ErrRetriesExhausted,
			)
		}

		testRetries++
		if err := r.transitionPhase(ctx, lc, store.JobStatusPatching, "job.test_retry", map[string]any{
			"exit_code": execRes.ExitCode,
			"retry":     testRetries,
			"output":    RedactAndTruncate(redactedOutput, 2048),
		}); err != nil {
			return loopResult{stats: stats}, err
		}

		messages = append(messages, llm.Message{
			Role:    llm.RoleUser,
			Content: buildTestFailurePrompt(execRes.ExitCode, lc.repo.TestCmd, redactedOutput, testRetries, r.cfg.MaxRetries),
		})
	}

	return loopResult{stats: stats}, newPhaseError(
		*lc.phase,
		defaultCodeForPhase(*lc.phase),
		fmt.Sprintf("maximum agent turn budget (%d) exhausted", r.cfg.MaxTotalTurns),
		ErrRetriesExhausted,
	)
}

func (r *Runner) runSandboxTests(ctx context.Context, sbx sandbox.Sandbox, testCmd string) (sandbox.ExecResult, error) {
	timeout := r.cfg.TestTimeout
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return sandbox.ExecResult{}, context.DeadlineExceeded
		}
		if remaining < timeout {
			timeout = remaining
		}
	}
	res, err := sbx.Exec(ctx, sandbox.ExecRequest{
		Cmd:     []string{"sh", "-c", testCmd},
		Timeout: timeout,
	})
	if err != nil {
		if errors.Is(err, sandbox.ErrExecTimeout) || errors.Is(err, context.DeadlineExceeded) {
			return sandbox.ExecResult{}, fmt.Errorf("%w: sandbox test execution timed out: %w", ErrJobTimeout, err)
		}
		if ctx.Err() != nil {
			return sandbox.ExecResult{}, ctx.Err()
		}
		return sandbox.ExecResult{}, newPhaseError(store.JobStatusTesting, ErrorCodeTestsFailed, fmt.Sprintf("sandbox test execution error: %v", err), err)
	}
	return res, nil
}

// extractAndValidatePostTestDiff extracts the final unified diff from the offline
// sandbox after tests pass and re-validates every diff header, path guardrail,
// Git file mode (rejecting 120000 symlinks and 160000 submodules), and clean host
// application BEFORE touching the host Git clone (FR-10, T-05).
func (r *Runner) extractAndValidatePostTestDiff(
	ctx context.Context,
	ws GitWorkspace,
	sbx sandbox.Sandbox,
	createdPaths []string,
) ([]byte, error) {
	var opts []sandbox.ExtractDiffOption
	if len(createdPaths) > 0 {
		opts = append(opts, sandbox.WithStagePaths(createdPaths...))
	}
	diffBytes, err := sbx.ExtractDiff(ctx, opts...)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, newPhaseError(store.JobStatusTesting, ErrorCodeDiffValidation, fmt.Sprintf("extract sandbox diff: %v", err), fmt.Errorf("%w: %w", ErrDiffRejected, err))
	}
	if len(strings.TrimSpace(string(diffBytes))) == 0 {
		return nil, newPhaseError(store.JobStatusTesting, ErrorCodeDiffValidation, "sandbox produced an empty diff after tests passed", ErrNoPatchProduced)
	}
	if len(diffBytes) > sandbox.MaxDiffBytes {
		return nil, newPhaseError(store.JobStatusTesting, ErrorCodeDiffValidation, fmt.Sprintf("extracted diff (%d bytes) exceeds %d byte cap", len(diffBytes), sandbox.MaxDiffBytes), ErrDiffRejected)
	}

	if err := mcp.ValidateUnifiedDiff(ws.WorkTreePath(), string(diffBytes)); err != nil {
		return nil, newPhaseError(store.JobStatusTesting, ErrorCodeDiffValidation, fmt.Sprintf("post-test diff rejected by security guardrails: %v", err), fmt.Errorf("%w: %w", ErrDiffRejected, err))
	}
	if err := r.deps.Git.CheckPatch(ctx, ws, diffBytes); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, newPhaseError(store.JobStatusTesting, ErrorCodeDiffValidation, fmt.Sprintf("host git apply --check rejected diff: %v", err), fmt.Errorf("%w: %w", ErrDiffRejected, err))
	}
	return diffBytes, nil
}

func marshalMCPEnvelope(tc llm.ToolCall) ([]byte, error) {
	args := tc.Arguments
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	env := struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}{
		Name:      tc.Name,
		Arguments: args,
	}
	return json.Marshal(env)
}

func formatMCPToolError(te *mcp.ToolError) string {
	payload := struct {
		Error struct {
			Code    mcp.ErrorCode `json:"code"`
			Message string        `json:"message"`
		} `json:"error"`
	}{}
	payload.Error.Code = te.Code
	payload.Error.Message = RedactAndTruncate(te.Message, 2048)
	raw, err := json.Marshal(payload)
	if err != nil {
		return `{"error":{"code":"INTERNAL_ERROR","message":"tool failed"}}`
	}
	return string(raw)
}

func formatSandboxTestOutput(res sandbox.ExecResult, maxBytes int) string {
	var parts []string
	if out := strings.TrimSpace(string(res.Stdout)); out != "" {
		parts = append(parts, out)
	}
	if errOut := strings.TrimSpace(string(res.Stderr)); errOut != "" {
		parts = append(parts, errOut)
	}
	return RedactAndTruncateTail(strings.Join(parts, "\n"), maxBytes)
}
