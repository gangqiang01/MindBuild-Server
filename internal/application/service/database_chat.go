package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/common"
	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/logger"
	"github.com/Tencent/WeKnora/internal/models/chat"
	"github.com/Tencent/WeKnora/internal/types"
)

type databaseChatPlan struct {
	UseDatabase *bool  `json:"use_database"`
	SourceID    string `json:"data_source_id"`
	SQL         string `json:"sql"`
}

func (s *DatabaseAccess) AnswerDatabaseQuestion(ctx context.Context, kbIDs []string, question, modelID string, modelTenantID uint64) (*types.DatabaseQueryContext, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	sources, err := s.databaseSources(ctx, kbIDs)
	if err != nil {
		return nil, err
	}
	if len(sources) == 0 {
		logger.Info(ctx, "Database chat routing skipped: no active query-enabled sources in the selected knowledge scope")
		return nil, nil
	}
	schemas := make([]json.RawMessage, 0, len(sources))
	total := 0
	for _, source := range sources {
		schema, err := s.QueryDatabase(ctx, source.ID, "", "")
		if err != nil {
			return nil, fmt.Errorf("read database query schema: %w", err)
		}
		raw, err := json.Marshal(struct {
			databaseSourceRef
			Schema any `json:"schema"`
		}{source, schema})
		if err != nil {
			return nil, err
		}
		total += len(raw)
		if total > 128<<10 {
			return nil, errors.New("database schema is too large; narrow the selected knowledge base scope")
		}
		schemas = append(schemas, raw)
	}
	plan, err := s.requestDatabaseChatPlan(types.WithExecutionTenant(ctx, modelTenantID), modelID, question, sources, schemas)
	if err != nil || plan == nil {
		return nil, err
	}
	result, err := s.QueryDatabase(ctx, plan.SourceID, plan.SQL, question)
	if err != nil {
		return nil, fmt.Errorf("execute read-only database query: %w", err)
	}
	query, ok := result.(*datasource.QueryResult)
	if !ok || query == nil {
		return nil, errors.New("database query returned an invalid result")
	}
	resultJSON, err := json.Marshal(query)
	if err != nil {
		return nil, err
	}
	sourceName := ""
	for _, source := range sources {
		if source.ID == plan.SourceID {
			sourceName = source.Name
			break
		}
	}
	return &types.DatabaseQueryContext{
		SourceID: plan.SourceID, SourceName: sourceName, SQL: query.SQL, ResultJSON: string(resultJSON),
	}, nil
}

func (s *DatabaseAccess) requestDatabaseChatPlan(ctx context.Context, modelID, question string, sources []databaseSourceRef, schemas []json.RawMessage) (*databaseChatPlan, error) {
	raw, err := json.Marshal(schemas)
	if err != nil {
		return nil, err
	}
	model, err := s.sqlGenerationModel(ctx, modelID)
	if err != nil {
		return nil, err
	}
	thinking := false
	response, err := model.Chat(types.WithLLMCallMetadata(ctx, "database_chat_plan", ""), []chat.Message{
		{Role: "system", Content: databaseSQLRules + `
Choose the evidence source by the supplied live schema, not by whether the question sounds like an explanation.
Business record lookups include entity attributes, product capabilities, supported devices/platforms/chipsets, compatibility, relationships, lists and statistics.
These are database questions when the selected records can supply evidence, even when the answer is prose stored in description, detail or other text columns.
For example, "Which devices does this product support?" is a product-record lookup when a product table contains descriptions or compatibility fields.
The requested concept need not have its own table or an identically named column: select the relevant record's available text/attribute fields for the answer.
Prefer these live records over imported documents for related business-data questions; do not require counts, real-time wording, or an explicit SQL request.
Use document retrieval for document-specific instructions/explanations or questions unrelated to the supplied business schema, not merely because the requested attribute is textual.
If the question contains both original wording and a context-resolved rewrite, preserve entity names from the original wording, including spelling and spacing. Use the rewrite only to resolve conversational references, never to rename an entity.
For a related business-data question, return {"use_database":true,"data_source_id":"<supplied ID>","sql":"<SELECT>"}.
For a document-specific question, greeting or unrelated question, return {"use_database":false,"data_source_id":"","sql":""}.
Do not treat missing imported documents as missing database data. Database-only sources are queried live.
If a related business question cannot be answered with supported SQL, keep use_database true and sql empty.
Never choose an ID outside the supplied sources. Return only JSON.`},
		{Role: "user", Content: "Sources and query schemas:\n" + string(raw) + "\nQuestion:\n" + question},
	}, &chat.ChatOptions{Temperature: 0, MaxTokens: 4096, Thinking: &thinking})
	if err != nil {
		return nil, fmt.Errorf("plan database question: %w", err)
	}
	if response == nil {
		return nil, errors.New("database query planning returned no response")
	}
	var plan databaseChatPlan
	if err := common.ParseLLMJsonResponse(response.Content, &plan); err != nil || plan.UseDatabase == nil {
		return nil, errors.New("database query planning returned an invalid decision")
	}
	plan.SQL = strings.TrimSpace(plan.SQL)
	if !*plan.UseDatabase {
		if plan.SQL != "" || plan.SourceID != "" {
			return nil, errors.New("database query planning returned an inconsistent decision")
		}
		logger.Infof(ctx, "Database chat route selected: documents (candidate_sources=%d)", len(sources))
		return nil, nil
	}
	var selected *databaseSourceRef
	for i := range sources {
		if sources[i].ID == plan.SourceID {
			selected = &sources[i]
			break
		}
	}
	if selected == nil || plan.SQL == "" {
		return nil, errors.New("could not plan a supported query in the authorized database scope; clarify the question")
	}
	logger.Infof(ctx, "Database chat route selected: database (source_id=%s)", selected.ID)
	return &plan, nil
}
