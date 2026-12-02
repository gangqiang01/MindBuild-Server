package tools

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type businessQueryFixture struct{ calls int }

func (*businessQueryFixture) ListDatabaseSources(context.Context, []string) (any, error) {
	return []string{}, nil
}
func (*businessQueryFixture) DatabaseSourceKB(context.Context, string) (string, error) {
	return "kb", nil
}
func (f *businessQueryFixture) QueryDatabase(context.Context, string, string, string) (any, error) {
	f.calls++
	return map[string]any{"sql": "SELECT id FROM ai.tickets LIMIT 100"}, nil
}

func TestBusinessQueryToolEnforcesScopeAndRetryBudget(t *testing.T) {
	executor := &businessQueryFixture{}
	tool := NewQueryDatabaseTool(executor, nil)
	args := json.RawMessage(`{"data_source_id":"source","sql":"SELECT id FROM ai.tickets","question":"ticket ids"}`)
	result, err := tool.Execute(context.Background(), args)
	require.NoError(t, err)
	require.False(t, result.Success)
	require.Zero(t, executor.calls)
	tool.kbIDs = []string{"kb"}
	for range 3 {
		result, err = tool.Execute(context.Background(), args)
		require.NoError(t, err)
		require.True(t, result.Success)
	}
	result, err = tool.Execute(context.Background(), args)
	require.NoError(t, err)
	require.False(t, result.Success)
	require.Equal(t, 3, executor.calls)
	require.Implements(t, (*types.Tool)(nil), tool)
}
