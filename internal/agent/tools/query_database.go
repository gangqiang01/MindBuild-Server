package tools

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync/atomic"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/utils"
)

type BusinessDatabaseExecutor interface {
	QueryDatabase(context.Context, string, string, string) (any, error)
	DatabaseSourceKB(context.Context, string) (string, error)
	ListDatabaseSources(context.Context, []string) (any, error)
}

type QueryDatabaseInput struct {
	DataSourceID string `json:"data_source_id,omitempty" jsonschema:"Database source ID. Omit to list accessible sources in the current knowledge scope."`
	SQL          string `json:"sql" jsonschema:"Read-only SELECT over the selected tables. Empty returns the selected live table schema."`
	Question     string `json:"question" jsonschema:"Original user question and metric definition for audit. Required for execution."`
}

type QueryDatabaseTool struct {
	BaseTool
	executor BusinessDatabaseExecutor
	kbIDs    []string
	attempts atomic.Int32
}

func NewQueryDatabaseTool(executor BusinessDatabaseExecutor, targets types.SearchTargets) *QueryDatabaseTool {
	return &QueryDatabaseTool{
		BaseTool: NewBaseTool(ToolQueryDatabase,
			"Query an external business database over a read-only connection. "+
				"Never use this for the application's internal tables. Retrieve the selected schema first. "+
				"Only the supported SELECT subset is allowed; writes, files, sensitive fields, CTEs, joins and arbitrary functions are rejected. "+
				"Return the executed SQL, metric definition and truncation warning with the answer. "+
				"At most two correction attempts are allowed; never retry access denials.",
			utils.GenerateSchema[QueryDatabaseInput]()),
		executor: executor, kbIDs: targets.GetAllKnowledgeBaseIDs(),
	}
}

func (t *QueryDatabaseTool) Execute(ctx context.Context, args json.RawMessage) (*types.ToolResult, error) {
	var input QueryDatabaseInput
	if err := json.Unmarshal(args, &input); err != nil {
		return &types.ToolResult{Success: false, Error: "invalid database query arguments"}, nil
	}
	if t.executor == nil {
		return nil, errors.New("database query service is unavailable")
	}
	if input.DataSourceID == "" {
		result, err := t.executor.ListDatabaseSources(ctx, t.kbIDs)
		if err != nil {
			return &types.ToolResult{Success: false, Error: err.Error()}, nil
		}
		encoded, err := json.Marshal(result)
		if err != nil {
			return nil, err
		}
		return &types.ToolResult{Success: true, Output: string(encoded)}, nil
	}
	kbID, err := t.executor.DatabaseSourceKB(ctx, input.DataSourceID)
	if err != nil || !slices.Contains(t.kbIDs, kbID) {
		return &types.ToolResult{Success: false, Error: "database source is outside the authorized knowledge scope"}, nil
	}
	if input.SQL != "" && t.attempts.Add(1) > 3 {
		return &types.ToolResult{Success: false, Error: "database query retry budget exhausted"}, nil
	}
	result, err := t.executor.QueryDatabase(ctx, input.DataSourceID, input.SQL, input.Question)
	if err != nil {
		return &types.ToolResult{Success: false, Error: err.Error()}, nil
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	return &types.ToolResult{Success: true, Output: string(encoded)}, nil
}
