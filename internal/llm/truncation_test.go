package llm

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestEstimatePromptTokens(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		req     ChatRequest
		wantMin int
		wantMax int
	}{
		{
			name:    "empty request returns zero",
			req:     ChatRequest{},
			wantMin: 0,
			wantMax: 0,
		},
		{
			name: "short prompt with system and user messages",
			req: ChatRequest{
				Messages: []Message{
					{Role: RoleSystem, Content: "You are a code assistant."},
					{Role: RoleUser, Content: "Fix the bug in main.go"},
				},
			},
			wantMin: 15,
			wantMax: 40,
		},
		{
			name: "includes tool definitions and assistant tool call history",
			req: ChatRequest{
				Messages: []Message{
					{Role: RoleUser, Content: strings.Repeat("a", 400)},
					{
						Role: RoleAssistant,
						ToolCalls: []ToolCall{
							{ID: "call_1", Name: "read_file", Arguments: json.RawMessage(`{"path":"internal/foo.go"}`)},
						},
					},
					{Role: RoleTool, ToolCallID: "call_1", ToolName: "read_file", Content: strings.Repeat("b", 400)},
				},
				Tools: []ToolDefinition{
					{Name: "read_file", Description: "Read a file", Parameters: json.RawMessage(`{"type":"object"}`)},
				},
			},
			wantMin: 220,
			wantMax: 280,
		},
		{
			name: "large repo map prompt matches spike-003 scale",
			req: ChatRequest{
				Messages: []Message{
					{Role: RoleSystem, Content: strings.Repeat("x", 29200)},
				},
			},
			wantMin: 7300,
			wantMax: 7320,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := EstimatePromptTokens(tc.req)
			if got < tc.wantMin || got > tc.wantMax {
				t.Fatalf("EstimatePromptTokens() = %d, want in [%d, %d]", got, tc.wantMin, tc.wantMax)
			}
		})
	}
}

func TestCheckTruncation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		estimated      int
		reported       int
		numCtx         int
		minEstimated   int
		minRatio       float64
		wantErr        bool
		wantErrSubstr  string
		wantSentinelIs error
	}{
		{
			name:           "spike-003 silent truncation 7312 to 2050 fires ErrPromptTruncated",
			estimated:      7312,
			reported:       2050,
			numCtx:         8192,
			minEstimated:   DefaultTruncationMinTokens,
			minRatio:       DefaultTruncationMinRatio,
			wantErr:        true,
			wantErrSubstr:  "reported 2050 prompt tokens is below 65% of estimated 7312 tokens (num_ctx=8192)",
			wantSentinelIs: ErrPromptTruncated,
		},
		{
			name:           "half-context truncation 7312 to 4096 fires ErrPromptTruncated",
			estimated:      7312,
			reported:       4096,
			numCtx:         8192,
			minEstimated:   DefaultTruncationMinTokens,
			minRatio:       DefaultTruncationMinRatio,
			wantErr:        true,
			wantErrSubstr:  "reported 4096 prompt tokens",
			wantSentinelIs: ErrPromptTruncated,
		},
		{
			name:           "openai truncation without num_ctx omits num_ctx suffix",
			estimated:      4000,
			reported:       1500,
			numCtx:         0,
			minEstimated:   DefaultTruncationMinTokens,
			minRatio:       DefaultTruncationMinRatio,
			wantErr:        true,
			wantErrSubstr:  "reported 1500 prompt tokens is below 65% of estimated 4000 tokens",
			wantSentinelIs: ErrPromptTruncated,
		},
		{
			name:         "healthy prompt evaluation passes",
			estimated:    7312,
			reported:     7312,
			numCtx:       8192,
			minEstimated: DefaultTruncationMinTokens,
			minRatio:     DefaultTruncationMinRatio,
			wantErr:      false,
		},
		{
			name:         "dense BPE compression above threshold passes",
			estimated:    3500,
			reported:     2600,
			numCtx:       8192,
			minEstimated: DefaultTruncationMinTokens,
			minRatio:     DefaultTruncationMinRatio,
			wantErr:      false,
		},
		{
			name:         "tiny prompt below minEstimatedTokens skips audit",
			estimated:    100,
			reported:     20,
			numCtx:       8192,
			minEstimated: DefaultTruncationMinTokens,
			minRatio:     DefaultTruncationMinRatio,
			wantErr:      false,
		},
		{
			name:         "zero reported tokens (omitted usage) skips audit",
			estimated:    5000,
			reported:     0,
			numCtx:       8192,
			minEstimated: DefaultTruncationMinTokens,
			minRatio:     DefaultTruncationMinRatio,
			wantErr:      false,
		},
		{
			name:           "minEstimatedTokens zero audits small prompts",
			estimated:      40,
			reported:       10,
			numCtx:         4096,
			minEstimated:   0,
			minRatio:       0.65,
			wantErr:        true,
			wantErrSubstr:  "reported 10 prompt tokens is below 65% of estimated 40 tokens",
			wantSentinelIs: ErrPromptTruncated,
		},
		{
			name:           "invalid minRatio falls back to DefaultTruncationMinRatio",
			estimated:      1000,
			reported:       600,
			numCtx:         0,
			minEstimated:   256,
			minRatio:       -1,
			wantErr:        true,
			wantErrSubstr:  "reported 600 prompt tokens is below 65% of estimated 1000 tokens",
			wantSentinelIs: ErrPromptTruncated,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := CheckTruncation(tc.estimated, tc.reported, tc.numCtx, tc.minEstimated, tc.minRatio)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("CheckTruncation() = nil, want error containing %q", tc.wantErrSubstr)
				}
				if !errors.Is(err, tc.wantSentinelIs) {
					t.Fatalf("errors.Is(%v, %v) = false", err, tc.wantSentinelIs)
				}
				if !strings.Contains(err.Error(), tc.wantErrSubstr) {
					t.Fatalf("err.Error() = %q, want substring %q", err.Error(), tc.wantErrSubstr)
				}
				truncErr, ok := errors.AsType[*TruncationError](err)
				if !ok {
					t.Fatalf("expected *TruncationError, got %T", err)
				}
				if truncErr.EstimatedTokens != tc.estimated || truncErr.ReportedTokens != tc.reported {
					t.Fatalf("TruncationError counts = (%d, %d), want (%d, %d)",
						truncErr.EstimatedTokens, truncErr.ReportedTokens, tc.estimated, tc.reported)
				}
				return
			}
			if err != nil {
				t.Fatalf("CheckTruncation() unexpected error: %v", err)
			}
		})
	}
}
