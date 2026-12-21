package llm

import (
	"math"
)

const (
	bytesPerTokenEstimate  = 4
	perMessageMarginTokens = 4
	perToolMarginTokens    = 8
)

// EstimatePromptTokens estimates the pre-request prompt token count using the
// bytes/4 heuristic plus per-message and per-tool framing overhead (FR-09, T-09).
func EstimatePromptTokens(req ChatRequest) int {
	var totalBytes int
	for _, msg := range req.Messages {
		totalBytes += len(msg.Role) + len(msg.Content) + len(msg.ToolCallID) + len(msg.ToolName)
		for _, tc := range msg.ToolCalls {
			totalBytes += len(tc.ID) + len(tc.Name) + len(tc.Arguments)
		}
	}
	for _, tool := range req.Tools {
		totalBytes += len(tool.Name) + len(tool.Description) + len(tool.Parameters)
	}

	if totalBytes == 0 && len(req.Messages) == 0 && len(req.Tools) == 0 {
		return 0
	}

	estimated := (totalBytes + bytesPerTokenEstimate - 1) / bytesPerTokenEstimate
	estimated += len(req.Messages)*perMessageMarginTokens + len(req.Tools)*perToolMarginTokens
	return estimated
}

// CheckTruncation compares upstream-reported prompt tokens (prompt_eval_count or
// prompt_tokens) against the pre-request estimated token count and fails fast with
// *TruncationError (wrapping ErrPromptTruncated) if the reported count drops
// significantly below the estimate (FR-09, T-09).
func CheckTruncation(estimatedTokens, reportedTokens, numCtx, minEstimatedTokens int, minRatio float64) error {
	if reportedTokens <= 0 {
		return nil
	}
	if estimatedTokens < minEstimatedTokens {
		return nil
	}
	if math.IsNaN(minRatio) || math.IsInf(minRatio, 0) || minRatio <= 0 || minRatio > 1 {
		minRatio = DefaultTruncationMinRatio
	}

	minExpected := math.Floor(float64(estimatedTokens) * minRatio)
	if float64(reportedTokens) < minExpected {
		return &TruncationError{
			EstimatedTokens: estimatedTokens,
			ReportedTokens:  reportedTokens,
			NumCtx:          numCtx,
			MinRatio:        minRatio,
		}
	}
	return nil
}
