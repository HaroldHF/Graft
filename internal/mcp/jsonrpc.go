package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

const (
	mcpProtocolVersion = "2024-11-05"
	mcpServerName      = "graft-mcp"
	mcpServerVersion   = "1.0.0"

	jsonRPCParseError     = -32700
	jsonRPCInvalidRequest = -32600
	jsonRPCMethodNotFound = -32601
	jsonRPCInvalidParams  = -32602
)

var allowedJSONRPCRequestKeys = map[string]struct{}{
	"jsonrpc": {},
	"id":      {},
	"method":  {},
	"params":  {},
}

type jsonRPCRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type jsonRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *jsonRPCError   `json:"error,omitempty"`
}

type jsonRPCError struct {
	Code    int               `json:"code"`
	Message string            `json:"message"`
	Data    map[string]string `json:"data,omitempty"`
}

type mcpTextContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type mcpCallToolResult struct {
	Content []mcpTextContent `json:"content"`
	IsError bool             `json:"isError"`
}

// HandleJSONRPC processes an MCP JSON-RPC 2.0 request (initialize,
// notifications/initialized, tools/list, tools/call) while enforcing the 256 KiB
// pre-parse payload cap. Notifications return (nil, nil).
func (s *Server) HandleJSONRPC(ctx context.Context, raw []byte) ([]byte, error) {
	if ctx == nil {
		return nil, newToolError(CodeInternal, ErrInternal, "context is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if len(raw) > MaxPayloadBytes {
		return marshalJSONRPCError(json.RawMessage("null"), jsonRPCInvalidRequest, fmt.Sprintf("JSON-RPC payload (%d bytes) exceeds %d byte limit", len(raw), MaxPayloadBytes), CodePayloadTooLarge)
	}
	if bytes.IndexByte(raw, 0x00) >= 0 {
		return marshalJSONRPCError(json.RawMessage("null"), jsonRPCParseError, "JSON-RPC payload must not contain NUL bytes", CodeInvalidSchema)
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return marshalJSONRPCError(json.RawMessage("null"), jsonRPCParseError, "empty JSON-RPC payload", CodeInvalidSchema)
	}

	// Separate JSON syntax errors (-32700 Parse error) from valid-JSON shape/depth errors (-32600 Invalid Request).
	if err := checkJSONSyntax(trimmed); err != nil {
		if errors.Is(err, errJSONDepthExceeded) {
			return marshalJSONRPCError(json.RawMessage("null"), jsonRPCInvalidRequest, err.Error(), CodeInvalidSchema)
		}
		return marshalJSONRPCError(json.RawMessage("null"), jsonRPCParseError, err.Error(), CodeInvalidSchema)
	}
	if trimmed[0] != '{' {
		return marshalJSONRPCError(json.RawMessage("null"), jsonRPCInvalidRequest, "JSON-RPC payload must be a JSON object (batches are not supported)", CodeInvalidSchema)
	}
	if err := checkStrictJSONObject(trimmed, allowedJSONRPCRequestKeys); err != nil {
		return marshalJSONRPCError(json.RawMessage("null"), jsonRPCInvalidRequest, err.Error(), CodeInvalidSchema)
	}

	var req jsonRPCRequest
	if err := decodeStrictJSON(trimmed, &req); err != nil {
		return marshalJSONRPCError(json.RawMessage("null"), jsonRPCInvalidRequest, err.Error(), CodeInvalidSchema)
	}

	id, hasValidID := validateJSONRPCID(req.ID)
	if len(req.ID) > 0 && !hasValidID {
		return marshalJSONRPCError(json.RawMessage("null"), jsonRPCInvalidRequest, "request 'id' must be a JSON string or number", CodeInvalidSchema)
	}
	errID := id
	if len(errID) == 0 {
		errID = json.RawMessage("null")
	}

	if req.JSONRPC != "2.0" || strings.TrimSpace(req.Method) == "" {
		return marshalJSONRPCError(errID, jsonRPCInvalidRequest, "jsonrpc must be '2.0' and method must be non-empty", CodeInvalidSchema)
	}

	// JSON-RPC notifications have no "id" member.
	if len(req.ID) == 0 {
		if strings.HasPrefix(req.Method, "notifications/") {
			return nil, nil
		}
		return marshalJSONRPCError(json.RawMessage("null"), jsonRPCInvalidRequest, "request missing required 'id'", CodeInvalidSchema)
	}

	switch req.Method {
	case "initialize":
		if err := validateOptionalObjectParams(req.Params); err != nil {
			return marshalJSONRPCError(id, jsonRPCInvalidParams, err.Error(), CodeInvalidSchema)
		}
		return marshalJSONRPCResult(id, map[string]any{
			"protocolVersion": mcpProtocolVersion,
			"capabilities": map[string]any{
				"tools": map[string]any{},
			},
			"serverInfo": map[string]string{
				"name":    mcpServerName,
				"version": mcpServerVersion,
			},
		})

	case "tools/list":
		if err := validateOptionalObjectParams(req.Params); err != nil {
			return marshalJSONRPCError(id, jsonRPCInvalidParams, err.Error(), CodeInvalidSchema)
		}
		return marshalJSONRPCResult(id, map[string]any{
			"tools": s.ListTools(),
		})

	case "tools/call":
		call, err := ValidateMCPToolCall(req.Params)
		if err != nil {
			return marshalJSONRPCError(id, jsonRPCInvalidParams, err.Error(), CodeOf(err))
		}
		res, err := s.ExecuteToolCall(ctx, call)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, err
			}
			return marshalJSONRPCResult(id, mcpCallToolResult{
				Content: []mcpTextContent{
					{
						Type: "text",
						Text: err.Error(),
					},
				},
				IsError: true,
			})
		}
		return marshalJSONRPCResult(id, mcpCallToolResult{
			Content: []mcpTextContent{
				{
					Type: "text",
					Text: res.Text,
				},
			},
			IsError: false,
		})

	default:
		return marshalJSONRPCError(id, jsonRPCMethodNotFound, fmt.Sprintf("method %q not found", req.Method), CodeUnknownTool)
	}
}

func validateJSONRPCID(raw json.RawMessage) (json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, false
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return nil, false
		}
		return trimmed, true
	}
	if (trimmed[0] >= '0' && trimmed[0] <= '9') || trimmed[0] == '-' {
		var n json.Number
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.UseNumber()
		if err := dec.Decode(&n); err != nil {
			return nil, false
		}
		var trailing any
		if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
			return nil, false
		}
		return trimmed, true
	}
	return nil, false
}

func validateOptionalObjectParams(raw json.RawMessage) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	if trimmed[0] != '{' {
		return errors.New("params must be a JSON object when provided")
	}
	return nil
}

func marshalJSONRPCResult(id json.RawMessage, result any) ([]byte, error) {
	resp := jsonRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	}
	b, err := json.Marshal(resp)
	if err != nil {
		return nil, newToolError(CodeInternal, ErrInternal, fmt.Sprintf("marshal json-rpc result: %v", err))
	}
	return b, nil
}

func marshalJSONRPCError(id json.RawMessage, rpcCode int, msg string, errCode ErrorCode) ([]byte, error) {
	resp := jsonRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error: &jsonRPCError{
			Code:    rpcCode,
			Message: msg,
			Data: map[string]string{
				"error_code": string(errCode),
			},
		},
	}
	b, err := json.Marshal(resp)
	if err != nil {
		return nil, newToolError(CodeInternal, ErrInternal, fmt.Sprintf("marshal json-rpc error: %v", err))
	}
	return b, nil
}
