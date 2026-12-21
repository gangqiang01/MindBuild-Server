package datasource

import (
	"context"

	"github.com/Tencent/WeKnora/internal/types"
)

// QueryResult is the read-only result of a database query executed by a
// QueryableConnector. It is defined here — in the datasource package, not in
// the dbdictionary package — so the QueryableConnector interface can reference
// it without an import cycle, and so every database backend (PostgreSQL, MySQL,
// and future SQL Server / Oracle / business-system connectors) shares one
// result shape. See docs/design/database-knowledge-source-adaptation.md.
type QueryResult struct {
	SQL       string   `json:"sql"`
	Columns   []string `json:"columns"`
	Rows      [][]any  `json:"rows"`
	Truncated bool     `json:"truncated"`
	Scope     []string `json:"scope"`
}

// QueryableConnector is implemented by data source connectors that support
// live read-only SQL queries (Text-to-SQL). It extends the sync-only Connector
// interface so a single registry entry can serve both vectorization (FetchAll)
// and Text-to-SQL (QuerySchema / Query).
//
// Consumers obtain a QueryableConnector from the ConnectorRegistry via a type
// assertion (registry.Get(type).(*QueryableConnector)); connectors that do not
// support querying simply omit these methods and the assertion fails, which is
// the intended availability check. Defining query capability as an interface
// (rather than methods on a concrete dbdictionary.Connector struct) is what
// lets additional backends reuse the DatabaseAccess / Text-to-SQL path without
// duplicating the dbdictionary package.
type QueryableConnector interface {
	Connector

	// QuerySchema introspects the live catalog for the selected query tables and
	// returns a normalized schema (columns, types, descriptions, enums) suitable
	// for SQL generation. Called with empty SQL by QueryDatabase to expose
	// schema to the routing LLM.
	QuerySchema(ctx context.Context, cfg *types.DataSourceConfig) ([]types.Resource, error)

	// ValidateQueryDraft validates a generated SQL draft against the live table
	// scope without reading business rows.
	ValidateQueryDraft(ctx context.Context, cfg *types.DataSourceConfig, sqlText string) error

	// Query executes a read-only SQL statement and returns its result.
	Query(ctx context.Context, cfg *types.DataSourceConfig, sqlText string) (*QueryResult, error)
}

// RowPreview is the result of previewing the rows a sync would ingest, used by
// the data source configuration flow to show a sample of rendered documents
// before persisting. Like QueryResult it lives in the datasource package so the
// RowPreviewConnector interface can reference it without an import cycle.
type RowPreview struct {
	Items     []types.FetchedItem `json:"items"`
	Truncated bool                `json:"truncated"`
}

// RowPreviewConnector is implemented by connectors that can preview the rows a
// sync would produce without advancing sync state. It is intentionally separate
// from QueryableConnector: row preview is a sync-configuration helper, not part
// of the Text-to-SQL query contract. Database connectors implement both; a
// future backend that only supports query (not sync) can omit this. Consumers
// obtain it via a type assertion on the connector obtained from the registry.
type RowPreviewConnector interface {
	// PreviewRows returns up to a small bound of rendered documents without
	// advancing sync state, so the configuration UI can show a sample.
	PreviewRows(ctx context.Context, cfg *types.DataSourceConfig) (*RowPreview, error)
}
