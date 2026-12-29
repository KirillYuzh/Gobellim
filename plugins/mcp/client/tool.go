package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	gobellim "github.com/KirillYuzh/Gobellim"
)

// ToolConfig declares one MCP tool as a gobellim tool. Operation, Permission
// and Target are supplied by the application; Tool.Annotations is deliberately
// ignored because it is untrusted server input.
type ToolConfig[Args, Result any] struct {
	// Client is the MCP client used for tools/call. Required.
	Client *Client
	// Tool is the discovery record. Tool.Name is required. Server descriptions
	// are untrusted text; Description overrides one.
	Tool Tool
	// Operation is the gobellim operation. It is never inferred from annotations.
	Operation gobellim.Operation
	// Permission is the RBAC permission checked by the Gate. Required.
	Permission string
	// Target binds the call to a resource and tenant. It is required for every
	// operation except OperationCompute.
	Target func(gobellim.Principal, Args) gobellim.Resource
	// Description overrides Tool.Description when non-empty.
	Description string
	// Decode turns a CallResult into Result. When nil, the wrapper uses
	// StructuredContent, or else the single text content block as JSON.
	Decode func(CallResult) (Result, error)
}

// NewTool validates cfg and builds a gobellim.Tool that calls the MCP server
// through Client. The returned tool still goes through the ordinary Gate: the
// wrapper never authorizes a call itself.
func NewTool[Args, Result any](cfg ToolConfig[Args, Result]) (gobellim.Tool[Args, Result], error) {
	var zero gobellim.Tool[Args, Result]
	if cfg.Client == nil {
		return zero, fmt.Errorf("%w: client is required", ErrInvalidConfig)
	}
	if err := validateToolText(cfg.Tool.Name, cfg.Tool.Description); err != nil {
		return zero, err
	}
	if int64(len(bytes.TrimSpace(cfg.Tool.InputSchema))) > cfg.Client.cfg.MaxSchemaBytes {
		return zero, fmt.Errorf("%w: tool schema exceeds %d bytes", ErrBudget, cfg.Client.cfg.MaxSchemaBytes)
	}
	if !schemaObject(cfg.Tool.InputSchema) {
		return zero, fmt.Errorf("%w: tool input schema must be a JSON object", ErrInvalidConfig)
	}
	if out := bytes.TrimSpace(cfg.Tool.OutputSchema); len(out) > 0 && !bytes.Equal(out, []byte("null")) {
		if int64(len(out)) > cfg.Client.cfg.MaxSchemaBytes {
			return zero, fmt.Errorf("%w: tool output schema exceeds %d bytes", ErrBudget, cfg.Client.cfg.MaxSchemaBytes)
		}
		if !schemaObject(out) {
			return zero, fmt.Errorf("%w: tool output schema must be a JSON object", ErrInvalidConfig)
		}
	}
	if cfg.Operation == gobellim.OperationUnknown || cfg.Operation > gobellim.OperationCompute {
		return zero, fmt.Errorf("%w: declare read, write, send, delete or compute", ErrInvalidConfig)
	}
	if strings.TrimSpace(cfg.Permission) == "" {
		return zero, fmt.Errorf("%w: permission is required", ErrInvalidConfig)
	}
	if cfg.Operation != gobellim.OperationCompute && cfg.Target == nil {
		return zero, fmt.Errorf("%w: Target is required for a %s operation", ErrInvalidConfig, cfg.Operation)
	}

	description := cfg.Description
	if description == "" {
		description = cfg.Tool.Description
	}
	if err := validateToolText(cfg.Tool.Name, description); err != nil {
		return zero, err
	}
	name := cfg.Tool.Name
	permission := strings.TrimSpace(cfg.Permission)
	return gobellim.Tool[Args, Result]{
		Name:        name,
		Description: description,
		Operation:   cfg.Operation,
		Permission:  permission,
		Target:      cfg.Target,
		Run: func(ctx context.Context, p gobellim.Principal, args Args) (Result, error) {
			var zeroResult Result
			raw, err := json.Marshal(args)
			if err != nil {
				return zeroResult, fmt.Errorf("%w: encode arguments", ErrInvalidArgs)
			}
			res, err := cfg.Client.CallTool(ctx, name, raw)
			if err != nil {
				return zeroResult, err
			}
			if res.IsError {
				return zeroResult, errors.New("mcp: tool reported an error")
			}
			return decodeToolResult(res, cfg.Decode)
		},
	}, nil
}

func decodeToolResult[Result any](res CallResult, decode func(CallResult) (Result, error)) (Result, error) {
	if decode != nil {
		return decode(res)
	}
	var zero Result
	if structured := bytes.TrimSpace(res.StructuredContent); len(structured) > 0 && !bytes.Equal(structured, []byte("null")) {
		var out Result
		if err := json.Unmarshal(structured, &out); err != nil {
			return zero, fmt.Errorf("%w: decode structured content", ErrInvalidResponse)
		}
		return out, nil
	}
	var text string
	count := 0
	for _, block := range res.Content {
		if block.Type == "text" {
			text = block.Text
			count++
		}
	}
	if count != 1 {
		return zero, fmt.Errorf("%w: expected exactly one text content block", ErrInvalidResponse)
	}
	var out Result
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		return zero, fmt.Errorf("%w: decode text content", ErrInvalidResponse)
	}
	return out, nil
}
