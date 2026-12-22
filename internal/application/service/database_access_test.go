package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/datasource/connector/dbdictionary"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/types/interfaces"
	"github.com/Tencent/WeKnora/internal/utils"
	"github.com/hibiken/asynq"
	"github.com/stretchr/testify/require"
)

type databaseMemberFixture struct {
	interfaces.TenantMemberRepository
	member *types.TenantMember
}

func (r databaseMemberFixture) Get(context.Context, string, uint64) (*types.TenantMember, error) {
	return r.member, nil
}

type databaseSourceFixture struct {
	interfaces.DataSourceRepository
	ds *types.DataSource
}

func (r databaseSourceFixture) FindByID(context.Context, string) (*types.DataSource, error) {
	return r.ds, nil
}
func (r databaseSourceFixture) FindByKnowledgeBase(context.Context, string) ([]*types.DataSource, error) {
	return []*types.DataSource{r.ds}, nil
}

type databaseKBFixture struct {
	interfaces.KnowledgeBaseService
	modelID string
}

func (r databaseKBFixture) GetKnowledgeBaseByID(context.Context, string) (*types.KnowledgeBase, error) {
	return &types.KnowledgeBase{ID: "kb", TenantID: 42, SummaryModelID: r.modelID}, nil
}

type databaseAuditFixture struct {
	interfaces.AuditLogService
	calls  int
	failAt int
}

func (r *databaseAuditFixture) Log(context.Context, *types.AuditLog) error {
	r.calls++
	if r.failAt == 0 || r.calls == r.failAt {
		return errors.New("fixture audit unavailable")
	}
	return nil
}

func TestDatabaseQueryRequiresDurableAudit(t *testing.T) {
	utils.SetSSRFWhitelistFromRaw("10.12.34.56")
	t.Cleanup(func() { utils.SetSSRFWhitelistFromRaw("") })
	registry := datasource.NewConnectorRegistry()
	require.NoError(t, registry.Register(dbdictionary.NewPostgresConnector()))
	require.NoError(t, registry.Register(dbdictionary.NewPostgresDatabaseConnector()))
	ds := &types.DataSource{
		ID: "source", TenantID: 42, KnowledgeBaseID: "kb", Type: types.ConnectorTypePostgresDictionary,
		Status: types.DataSourceStatusActive,
		Config: types.JSON(`{"credentials":{"host":"10.12.34.56","port":"5432","database":"support","username":"reader","password":"fixture-password"},"resource_ids":["pgdict:ai.tickets"]}`),
	}
	member := &types.TenantMember{Role: types.TenantRoleViewer, Status: types.TenantMemberStatusActive}
	audit := &databaseAuditFixture{}
	svc := NewDatabaseAccess(databaseSourceFixture{ds: ds}, databaseMemberFixture{member: member}, databaseKBFixture{}, audit, registry, nil)
	ctx := types.WithCaller(context.WithValue(context.Background(), types.UserIDContextKey, "user"), types.Caller{
		TenantID: 42, UserID: "user", Role: types.TenantRoleOwner,
	})
	ctx = context.WithValue(ctx, types.TenantIDContextKey, uint64(42))
	_, err := svc.QueryDatabase(ctx, "source", "SELECT id FROM ai.tickets", "ticket ids")
	require.ErrorContains(t, err, "audit storage")
	require.Equal(t, 1, audit.calls)

	audit.calls, audit.failAt = 0, 2
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = svc.QueryDatabase(canceled, "source", "DELETE FROM ai.tickets", "invalid query")
	require.ErrorContains(t, err, "completion audit")
	require.Equal(t, 2, audit.calls)

	member.Role = types.TenantRoleAdmin
	// No query-role gate remains: the schema path reaches the connector and
	// fails on the non-routable fixture address rather than on a role profile.
	_, err = svc.QueryDatabase(ctx, "source", "", "")
	require.Error(t, err)
	directory, err := svc.ListDatabaseSources(ctx, []string{"kb"})
	require.NoError(t, err)
	require.Len(t, directory, 1)
	member.Status = types.TenantMemberStatusInvited
	_, err = svc.QueryDatabase(ctx, "source", "", "")
	require.ErrorContains(t, err, "active workspace membership")
	member.Status, member.Role = types.TenantMemberStatusActive, types.TenantRoleViewer
	ds.TenantID = 43
	_, err = svc.QueryDatabase(ctx, "source", "", "")
	require.ErrorContains(t, err, "not available")
	ds.TenantID, ds.Type = 42, types.ConnectorTypePostgresDatabase
	_, err = svc.PreviewDatabaseRows(ctx, "source", nil, nil)
	require.ErrorContains(t, err, "contributor")
	member.Role = types.TenantRoleContributor
	audit.calls, audit.failAt = 0, 0
	_, err = svc.PreviewDatabaseRows(ctx, "source", nil, nil)
	require.ErrorContains(t, err, "audit storage")
	require.Equal(t, 1, audit.calls)
}

func TestDatabaseQueryRejectsMachinePrincipal(t *testing.T) {
	svc := &DatabaseAccess{}
	ctx := types.WithPrincipal(context.Background(), types.Principal{Type: types.PrincipalMCPEndpoint, ID: "endpoint"})
	_, err := svc.QueryDatabase(ctx, "source", "SELECT 1", "question")
	require.ErrorContains(t, err, "authenticated workspace member")
	_, err = svc.GenerateDatabaseSQL(ctx, "source", "question")
	require.ErrorContains(t, err, "authenticated workspace member")
}

func TestDisabledQueryIsNotDiscoverableOrAccessible(t *testing.T) {
	ds := &types.DataSource{
		ID: "source", TenantID: 42, KnowledgeBaseID: "kb", Type: types.ConnectorTypePostgresDatabase,
		Status: types.DataSourceStatusActive,
		Config: types.JSON(`{"type":"postgres_database","settings":{"query_enabled":false,"sync_enabled":true}}`),
	}
	member := &types.TenantMember{Role: types.TenantRoleViewer, Status: types.TenantMemberStatusActive}
	registry := datasource.NewConnectorRegistry()
	require.NoError(t, registry.Register(dbdictionary.NewPostgresDatabaseConnector()))
	svc := NewDatabaseAccess(databaseSourceFixture{ds: ds}, databaseMemberFixture{member: member}, databaseKBFixture{}, nil, registry, nil)
	ctx := types.WithCaller(context.WithValue(context.Background(), types.UserIDContextKey, "user"), types.Caller{
		TenantID: 42, UserID: "user", Role: types.TenantRoleViewer,
	})
	ctx = context.WithValue(ctx, types.TenantIDContextKey, uint64(42))
	directory, err := svc.ListDatabaseSources(ctx, []string{"kb"})
	require.NoError(t, err)
	require.Empty(t, directory)
	_, err = svc.QueryDatabase(ctx, ds.ID, "", "")
	require.ErrorIs(t, err, dbdictionary.ErrCapabilityDisabled)
	_, err = svc.GenerateDatabaseSQL(ctx, ds.ID, "question")
	require.ErrorIs(t, err, dbdictionary.ErrCapabilityDisabled)
}

type databaseSQLModelFixture struct {
	interfaces.ModelService
	model         chat.Chat
	metadata      *types.Model
	lookupErr     error
	chatRequested *bool
}

func (r databaseSQLModelFixture) GetModelByID(context.Context, string) (*types.Model, error) {
	return r.metadata, r.lookupErr
}

func (r databaseSQLModelFixture) GetChatModel(_ context.Context, id string) (chat.Chat, error) {
	if r.chatRequested != nil {
		*r.chatRequested = true
	}
	if id != "summary-model" {
		return nil, errors.New("unexpected model")
	}
	return r.model, nil
}

type databaseSQLChat interface {
	chat.Chat
}

type databaseSQLChatFixture struct {
	databaseSQLChat
	response *types.ChatResponse
	err      error
	messages []chat.Message
}

func (m *databaseSQLChatFixture) Chat(_ context.Context, messages []chat.Message, _ *chat.ChatOptions) (*types.ChatResponse, error) {
	m.messages = messages
	return m.response, m.err
}

func TestDatabaseSQLDraftModelResponse(t *testing.T) {
	schema := []types.Resource{{
		ExternalID: "pgrow:public.orders", Name: "public.orders", Type: "table",
		Metadata: map[string]any{
			"columns": []string{"id", "status"}, "column_descriptions": map[string]string{"status": "Order status"},
			"column_enums": map[string][]dbdictionary.ColumnEnum{"status": {{Value: "2", Label: "Successful"}}},
		},
	}}
	for _, tc := range []struct {
		name     string
		response *types.ChatResponse
		modelErr error
		wantErr  string
	}{
		{name: "draft", response: &types.ChatResponse{Content: `{"sql":" SELECT id FROM public.orders WHERE status = '2' "}`}},
		{name: "fenced", response: &types.ChatResponse{Content: "```json\n{\"sql\":\"SELECT id FROM public.orders WHERE status = '2'\"}\n```"}},
		{name: "bad json", response: &types.ChatResponse{Content: "SELECT id FROM orders"}, wantErr: "invalid JSON"},
		{name: "wrong shape", response: &types.ChatResponse{Content: `{"sql":42}`}, wantErr: "invalid JSON"},
		{name: "unsupported question", response: &types.ChatResponse{Content: `{"sql":""}`}, wantErr: "could not generate"},
		{name: "oversized sql", response: &types.ChatResponse{Content: `{"sql":"` + strings.Repeat("x", 16001) + `"}`}, wantErr: "could not generate"},
		{name: "no response", wantErr: "no response"},
		{name: "model failure", modelErr: errors.New("fixture unavailable"), wantErr: "fixture unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := &databaseSQLChatFixture{response: tc.response, err: tc.modelErr}
			// No source repository or business connection is needed to request a draft.
			svc := &DatabaseAccess{models: databaseSQLModelFixture{
				model: model, metadata: &types.Model{ID: "summary-model", Type: types.ModelTypeKnowledgeQA},
			}}
			draft, err := svc.requestSQLDraft(context.Background(), "summary-model", "postgres_database", "List successful orders", schema)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Nil(t, draft)
				return
			}
			require.NoError(t, err)
			require.Equal(t, "SELECT id FROM public.orders WHERE status = '2'", draft.SQL)
			require.Len(t, model.messages, 2)
			require.Contains(t, model.messages[1].Content, "postgres_database")
			require.Contains(t, model.messages[1].Content, "Order status")
			require.Contains(t, model.messages[1].Content, "Successful")
			require.Contains(t, model.messages[1].Content, "List successful orders")
		})
	}
}

func TestDatabaseChatPlan(t *testing.T) {
	sources := []databaseSourceRef{{ID: "source", Name: "Orders", Type: types.ConnectorTypePostgresDatabase}}
	schemas := []json.RawMessage{json.RawMessage(`{"data_source_id":"source","schema":[{"name":"public.orders","description":"Customer orders","columns":["id","status"]}]}`)}
	for _, tc := range []struct {
		name     string
		content  string
		modelErr error
		wantErr  string
		document bool
	}{
		{name: "live business query", content: `{"use_database":true,"data_source_id":"source","sql":" SELECT id FROM public.orders "}`},
		{name: "document question", content: `{"use_database":false,"data_source_id":"","sql":""}`, document: true},
		{name: "missing decision", content: `{"data_source_id":"source","sql":"SELECT id FROM public.orders"}`, wantErr: "invalid decision"},
		{name: "invalid json", content: `not JSON`, wantErr: "invalid decision"},
		{name: "wrong decision type", content: `{"use_database":"true"}`, wantErr: "invalid decision"},
		{name: "inconsistent document sql", content: `{"use_database":false,"sql":"SELECT id FROM public.orders"}`, wantErr: "inconsistent"},
		{name: "inconsistent document source", content: `{"use_database":false,"data_source_id":"source"}`, wantErr: "inconsistent"},
		{name: "unauthorized source", content: `{"use_database":true,"data_source_id":"other","sql":"SELECT id FROM public.orders"}`, wantErr: "authorized database scope"},
		{name: "unsupported question", content: `{"use_database":true,"data_source_id":"source","sql":""}`, wantErr: "supported query"},
		{name: "model failure", modelErr: errors.New("fixture unavailable"), wantErr: "fixture unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := &databaseSQLChatFixture{response: &types.ChatResponse{Content: tc.content}, err: tc.modelErr}
			svc := &DatabaseAccess{models: databaseSQLModelFixture{
				model: model, metadata: &types.Model{ID: "summary-model", Type: types.ModelTypeKnowledgeQA},
			}}
			plan, err := svc.requestDatabaseChatPlan(context.Background(), "summary-model", "List orders", sources, schemas)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Nil(t, plan)
				return
			}
			require.NoError(t, err)
			if tc.document {
				require.Nil(t, plan)
			} else {
				require.Equal(t, "source", plan.SourceID)
				require.Equal(t, "SELECT id FROM public.orders", plan.SQL)
			}
			require.Contains(t, model.messages[1].Content, "Customer orders")
			require.Contains(t, model.messages[1].Content, "List orders")
		})
	}
}

func TestDatabaseChatPlanProductAttributesUseTextRecords(t *testing.T) {
	const question = "Original user question:\nvisionStudio这个产品支持哪些设备\nContext-resolved rewrite:\nVision Studio产品支持哪些设备"
	const sqlText = "SELECT name, description, chips FROM tsu.products WHERE name = 'visionStudio'"
	model := &databaseSQLChatFixture{response: &types.ChatResponse{
		Content: `{"use_database":true,"data_source_id":"products-source","sql":"` + sqlText + `"}`,
	}}
	svc := &DatabaseAccess{models: databaseSQLModelFixture{
		model: model, metadata: &types.Model{ID: "summary-model", Type: types.ModelTypeKnowledgeQA},
	}}
	sources := []databaseSourceRef{{ID: "products-source", Name: "Products", Type: types.ConnectorTypePostgresDatabase}}
	schemas := []json.RawMessage{json.RawMessage(`{"data_source_id":"products-source","schema":[{
		"name":"tsu.products","metadata":{
			"columns":["name","description","chips"],
			"column_types":{"name":"varchar","description":"text","chips":"text"},
			"column_descriptions":{"name":"Product name","description":"Product description"}
		}}]}`)}
	plan, err := svc.requestDatabaseChatPlan(context.Background(), "summary-model", question, sources, schemas)
	require.NoError(t, err)
	require.NotNil(t, plan, "textual product attributes must be usable as database evidence")
	require.Equal(t, sqlText, plan.SQL)
	require.Contains(t, model.messages[0].Content, "supported devices/platforms/chipsets")
	require.Contains(t, model.messages[0].Content, "even when the answer is prose")
	require.Contains(t, model.messages[0].Content, "preserve entity names from the original wording")
	require.Contains(t, model.messages[1].Content, question)
	require.Contains(t, model.messages[1].Content, `"chips":"text"`)
}

func TestDatabaseSQLDraftRejectsUnavailableOrNonChatModel(t *testing.T) {
	for _, tc := range []struct {
		name     string
		metadata *types.Model
		err      error
		wantErr  string
	}{
		{name: "embedding", metadata: &types.Model{Name: "qwen3-embedding:4b", Type: types.ModelTypeEmbedding}, wantErr: "requires a chat (KnowledgeQA) model"},
		{name: "rerank", metadata: &types.Model{Type: types.ModelTypeRerank}, wantErr: "requires a chat (KnowledgeQA) model"},
		{name: "speech", metadata: &types.Model{Type: types.ModelTypeASR}, wantErr: "requires a chat (KnowledgeQA) model"},
		{name: "missing", wantErr: "summary model is unavailable"},
		{name: "lookup failure", err: errors.New("model not found"), wantErr: "summary model is unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chatRequested := false
			svc := &DatabaseAccess{models: databaseSQLModelFixture{
				metadata: tc.metadata, lookupErr: tc.err, chatRequested: &chatRequested,
			}}
			draft, err := svc.requestSQLDraft(context.Background(), "summary-model", "postgres_database", "List devices", nil)
			require.ErrorContains(t, err, tc.wantErr)
			require.Nil(t, draft)
			require.False(t, chatRequested, "invalid models must not initialize a chat client or call a provider")
		})
	}
}

func TestDatabaseSQLGenerationRequiresModelAndAudit(t *testing.T) {
	registry := datasource.NewConnectorRegistry()
	require.NoError(t, registry.Register(dbdictionary.NewPostgresDatabaseConnector()))
	ds := &types.DataSource{
		ID: "source", TenantID: 42, KnowledgeBaseID: "kb", Type: types.ConnectorTypePostgresDatabase,
		Status: types.DataSourceStatusActive, Config: types.JSON(`{"settings":{"query_enabled":true,"sync_enabled":false}}`),
	}
	member := &types.TenantMember{Role: types.TenantRoleViewer, Status: types.TenantMemberStatusActive}
	audit := &databaseAuditFixture{}
	svc := NewDatabaseAccess(databaseSourceFixture{ds: ds}, databaseMemberFixture{member: member}, databaseKBFixture{}, audit, registry, nil)
	ctx := types.WithCaller(context.WithValue(context.Background(), types.UserIDContextKey, "user"), types.Caller{
		TenantID: 42, UserID: "user", Role: types.TenantRoleViewer,
	})
	ctx = context.WithValue(ctx, types.TenantIDContextKey, uint64(42))
	_, err := svc.GenerateDatabaseSQL(ctx, ds.ID, "List orders")
	require.ErrorContains(t, err, "audit storage")
	require.Equal(t, 1, audit.calls)

	audit.calls, audit.failAt = 0, -1
	_, err = svc.GenerateDatabaseSQL(ctx, ds.ID, "List orders")
	require.ErrorContains(t, err, "model service is unavailable")
	require.Equal(t, 2, audit.calls)

	svc.models = databaseSQLModelFixture{}
	audit.calls = 0
	_, err = svc.GenerateDatabaseSQL(ctx, ds.ID, "List orders")
	require.ErrorContains(t, err, "configure the knowledge base summary model")
	require.Equal(t, 2, audit.calls)

	audit.calls, audit.failAt = 0, 2
	_, err = svc.GenerateDatabaseSQL(ctx, ds.ID, "List orders")
	require.ErrorContains(t, err, "completion audit")
	require.Equal(t, 2, audit.calls)

	for _, question := range []string{" ", strings.Repeat("x", 4001)} {
		_, err = svc.GenerateDatabaseSQL(ctx, ds.ID, question)
		require.ErrorContains(t, err, "question")
	}
	svc.inflight.Store(ds.ID, true)
	_, err = svc.GenerateDatabaseSQL(ctx, ds.ID, "List orders")
	require.ErrorContains(t, err, "already running")
	svc.inflight.Delete(ds.ID)
	ds.Status = types.DataSourceStatusPaused
	_, err = svc.GenerateDatabaseSQL(ctx, ds.ID, "List orders")
	require.ErrorContains(t, err, "must be active")
}

func TestDatabaseSyncScheduleRequiresEnabledSync(t *testing.T) {
	ds := &types.DataSource{
		Type: types.ConnectorTypePostgresDatabase, SyncSchedule: "0 0 */6 * * *",
		Config: types.JSON(`{"settings":{"sync_enabled":false,"query_enabled":true}}`),
	}

	require.ErrorContains(t, validateDatabaseSyncSchedule(ds), "schedule must be empty")
	ds.SyncSchedule = ""
	require.NoError(t, validateDatabaseSyncSchedule(ds))
	ds.Config = types.JSON(`{"settings":{"sync_enabled":true,"query_enabled":false}}`)
	ds.SyncSchedule = "0 0 */6 * * *"
	require.NoError(t, validateDatabaseSyncSchedule(ds))
}

func TestDisabledDatabaseSyncIsNotQueuedAndQueuedTaskIsCanceled(t *testing.T) {
	ds := &types.DataSource{
		ID: "source", TenantID: 42, KnowledgeBaseID: "kb",
		Type: types.ConnectorTypePostgresDatabase, Status: types.DataSourceStatusActive,
		Config: types.JSON(`{"type":"postgres_database","settings":{"sync_enabled":false,"query_enabled":true}}`),
	}
	syncLog := &types.SyncLog{ID: "log", DataSourceID: ds.ID, TenantID: ds.TenantID, Status: types.SyncLogStatusRunning}
	logs := &processSyncSyncLogRepo{logs: map[string]*types.SyncLog{syncLog.ID: syncLog}}
	registry := datasource.NewConnectorRegistry()
	require.NoError(t, registry.Register(dbdictionary.NewPostgresDatabaseConnector()))
	svc := &DataSourceService{
		dsRepo: databaseSourceFixture{ds: ds}, syncLogRepo: logs,
		kbService: databaseKBFixture{}, connectorRegistry: registry,
	}
	_, err := svc.ManualSync(context.Background(), ds.ID)
	require.ErrorIs(t, err, dbdictionary.ErrCapabilityDisabled)
	payload, err := json.Marshal(types.DataSourceSyncPayload{
		DataSourceID: ds.ID, TenantID: ds.TenantID, SyncLogID: syncLog.ID,
	})
	require.NoError(t, err)
	require.NoError(t, svc.ProcessSync(context.Background(), asynq.NewTask(types.TypeDataSourceSync, payload)))
	require.Equal(t, types.SyncLogStatusCanceled, syncLog.Status)
	require.NotNil(t, syncLog.FinishedAt)
}
