package chatpipeline

import (
	"context"
	"errors"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

type databaseQuestionFixture struct {
	calls    int
	kbIDs    []string
	question string
	result   *types.DatabaseQueryContext
	err      error
}

func (f *databaseQuestionFixture) AnswerDatabaseQuestion(_ context.Context, kbIDs []string, question, _ string, _ uint64) (*types.DatabaseQueryContext, error) {
	f.calls++
	f.kbIDs, f.question = kbIDs, question
	return f.result, f.err
}

func TestDatabaseQueryPluginScopeAndRouting(t *testing.T) {
	ctx := types.WithCaller(context.Background(), types.Caller{TenantID: 42, UserID: "user"})
	ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: "user"})
	target := types.SearchTarget{Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb", TenantID: 42}
	for _, tc := range []struct {
		name      string
		edit      func(*types.SearchTarget)
		principal *types.Principal
		result    *types.DatabaseQueryContext
		err       error
		skip      bool
	}{
		{name: "live database", result: &types.DatabaseQueryContext{SourceID: "source", SQL: "SELECT id FROM orders", ResultJSON: `{"rows":[]}`}},
		{name: "document route"},
		{name: "query error", err: errors.New("fixture query failed")},
		{name: "file scope", edit: func(s *types.SearchTarget) { s.Type = types.SearchTargetTypeKnowledge }, skip: true},
		{name: "explicit files", edit: func(s *types.SearchTarget) { s.KnowledgeIDs = []string{"file"} }, skip: true},
		{name: "tag scope", edit: func(s *types.SearchTarget) { s.TagIDs = []string{"tag"} }, skip: true},
		{name: "resolved tag scope", edit: func(s *types.SearchTarget) { s.ScopeTagIDs = []string{"tag"} }, skip: true},
		{name: "cross workspace", edit: func(s *types.SearchTarget) { s.TenantID = 43 }, skip: true},
		{name: "machine", principal: &types.Principal{Type: types.PrincipalMCPEndpoint, ID: "endpoint"}, skip: true},
		{name: "identity mismatch", principal: &types.Principal{Type: types.PrincipalWebUser, ID: "other"}, skip: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requestCtx := ctx
			if tc.principal != nil {
				requestCtx = types.WithPrincipal(ctx, *tc.principal)
			}
			selected := target
			if tc.edit != nil {
				tc.edit(&selected)
			}
			cm := &types.ChatManage{
				PipelineRequest: types.PipelineRequest{
					Query: "And successful ones?", SearchTargets: types.SearchTargets{nil, &selected, &selected},
				},
				PipelineState: types.PipelineState{
					RewriteQuery: "List successful orders", Intent: types.IntentKBSearch,
					MergeResult: []*types.SearchResult{{ID: "old"}},
				},
			}
			executor := &databaseQuestionFixture{result: tc.result, err: tc.err}
			plugin := &PluginDatabaseQuery{executor: executor}
			nextCalled := false
			err := plugin.OnEvent(requestCtx, types.DATABASE_QUERY, cm, func() *PluginError {
				nextCalled = true
				return nil
			})
			if tc.err != nil {
				require.NotNil(t, err)
				require.False(t, nextCalled, "database failures must not silently become document answers")
				return
			}
			require.Nil(t, err)
			require.True(t, nextCalled)
			if tc.skip {
				require.Zero(t, executor.calls)
				require.Len(t, cm.MergeResult, 1)
				return
			}
			require.Equal(t, []string{"kb"}, executor.kbIDs)
			require.Equal(t, "Original user question:\nAnd successful ones?\nContext-resolved rewrite:\nList successful orders", executor.question)
			require.Equal(t, tc.result, cm.DatabaseQuery)
			if tc.result != nil {
				require.False(t, cm.NeedsRetrieval())
				require.Empty(t, cm.MergeResult)
				into := &PluginIntoChatMessage{}
				require.Nil(t, into.OnEvent(ctx, types.INTO_CHAT_MESSAGE, cm, func() *PluginError { return nil }))
				require.Contains(t, cm.UserContent, tc.result.ResultJSON)
				messages := prepareMessagesWithHistory(cm)
				require.Contains(t, messages[0].Content, databaseAnswerInstructions)
				require.Equal(t, cm.UserContent, messages[len(messages)-1].Content)
			} else {
				require.True(t, cm.NeedsRetrieval())
				require.Len(t, cm.MergeResult, 1)
			}
		})
	}
}

func TestDatabaseQueryPreservesOriginalProductName(t *testing.T) {
	ctx := types.WithCaller(context.Background(), types.Caller{TenantID: 42, UserID: "user"})
	ctx = types.WithPrincipal(ctx, types.Principal{Type: types.PrincipalWebUser, ID: "user"})
	for _, rewrite := range []string{"Vision Studio产品支持哪些设备", "visionStudio这个产品支持哪些设备", ""} {
		t.Run(rewrite, func(t *testing.T) {
			executor := &databaseQuestionFixture{}
			cm := &types.ChatManage{
				PipelineRequest: types.PipelineRequest{
					Query: "visionStudio这个产品支持哪些设备",
					SearchTargets: types.SearchTargets{{
						Type: types.SearchTargetTypeKnowledgeBase, KnowledgeBaseID: "kb", TenantID: 42,
					}},
				},
				PipelineState: types.PipelineState{RewriteQuery: rewrite},
			}
			plugin := &PluginDatabaseQuery{executor: executor}
			require.Nil(t, plugin.OnEvent(ctx, types.DATABASE_QUERY, cm, func() *PluginError { return nil }))
			require.Contains(t, executor.question, "visionStudio这个产品支持哪些设备")
			if rewrite == "" || rewrite == cm.Query {
				require.Equal(t, cm.Query, executor.question)
			} else {
				require.Contains(t, executor.question, "Context-resolved rewrite:\n"+rewrite)
			}
		})
	}
}
