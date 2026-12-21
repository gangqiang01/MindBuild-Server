# WeKnora Data Source Sync Framework

## Overview

The data source sync framework enables WeKnora to automatically import and synchronize content from external platforms (Feishu, Notion, Confluence, etc.) into knowledge bases. This is the foundational layer upon which all specific connectors are built.

## Architecture

### Core Components

```
┌─────────────────────────────────────────────────────────────┐
│                     External Data Sources                  │
│     (Feishu, Notion, Confluence, GitHub, Google Drive...) │
└─────────────┬───────────────────────────────────────────────┘
              │
              ▼
┌─────────────────────────────────────────────────────────────┐
│                  Connector Registry & Adapters              │
│    Each platform (feishu/, notion/, confluence/, etc)     │
│           implements the Connector interface               │
└─────────────┬───────────────────────────────────────────────┘
              │
              ▼
┌─────────────────────────────────────────────────────────────┐
│            DataSourceService (Business Logic)               │
│  ├─ CreateDataSource / UpdateDataSource                    │
│  ├─ ManualSync / ListAvailableResources                    │
│  ├─ ValidateConnection / PauseDataSource                   │
│  └─ ProcessSync (asynq task handler)                       │
└─────────────┬───────────────────────────────────────────────┘
              │
              ▼
┌─────────────────────────────────────────────────────────────┐
│        HTTP Handler & API Routes (/api/v1/datasource)      │
│      REST endpoints for UI/programmatic access             │
└─────────────┬───────────────────────────────────────────────┘
              │
              ▼
┌─────────────────────────────────────────────────────────────┐
│              Database (MySQL / PostgreSQL)                  │
│  ├─ data_sources (configuration & state)                   │
│  └─ sync_logs (history & metadata)                         │
└─────────────────────────────────────────────────────────────┘
```

### Task Flow

```
Manual Trigger or Scheduled Job (cron)
        ↓
  Scheduler enqueues asynq Task
        ↓
  ProcessSync (task handler) executes
        ↓
  Connector.Fetch* methods pull data
        ↓
  Diff engine identifies changes (new/update/delete)
        ↓
  KnowledgeService creates/updates Knowledge entries
        ↓
  Documents parsed → chunks → vectors → indexed
```

## File Structure

```
internal/datasource/
├── connector.go          # Connector interface & registry
├── errors.go            # Error definitions
└── README.md            # This file

internal/types/
├── datasource.go        # Data models (DataSource, SyncLog, etc)
└── interfaces/datasource.go  # Service interfaces

internal/application/
├── repository/datasource_repo.go  # Database access layer
└── service/datasource_service.go  # Business logic

internal/handler/
└── datasource.go        # HTTP request handlers

internal/router/
├── router.go           # Route registration
├── task.go             # Asynq task registration
└── sync_task.go        # Lite mode task registration

migrations/versioned/
└── 000028_datasource_tables.up/down.sql  # Database schema
```

## Data Models

### DataSource
Represents a configured external data source:
- **ID**: Unique identifier
- **Type**: Connector type (feishu, notion, confluence, etc)
- **Config**: Encrypted credentials and configuration (JSON)
- **SyncSchedule**: Cron expression (e.g., "0 */6 * * *")
- **SyncMode**: "incremental" or "full"
- **Status**: active | paused | error
- **ConflictStrategy**: overwrite | skip
- **SyncDeletions**: Whether to sync deletions from source
- **LastSyncAt**: Timestamp of last successful sync
- **LastSyncCursor**: State for incremental sync
- **LastSyncResult**: Summary of last sync

### SyncLog
Tracks execution of each sync operation:
- **Status**: running | success | partial | failed | canceled
- **StartedAt/FinishedAt**: Execution timestamps
- **Items***: Counters (total, created, updated, deleted, skipped, failed)
- **ErrorMessage**: Error details if failed
- **Result**: Detailed sync result (JSON)

### Connector Interface
All external data sources implement this interface:

```go
type Connector interface {
    Type() string
    Validate(ctx, config) error
    ListResources(ctx, config) ([]Resource, error)
    FetchAll(ctx, config, resourceIDs) ([]FetchedItem, error)
    FetchIncremental(ctx, config, cursor) ([]FetchedItem, *SyncCursor, error)
}
```

## API Endpoints

### Data Source Management
```
POST   /api/v1/datasource              # Create
GET    /api/v1/datasource              # List (by kb_id)
GET    /api/v1/datasource/:id          # Get
PUT    /api/v1/datasource/:id          # Update
DELETE /api/v1/datasource/:id          # Delete
```

### Operations
```
POST   /api/v1/datasource/:id/validate      # Test connection
GET    /api/v1/datasource/:id/resources     # List available resources
POST   /api/v1/datasource/:id/sync          # Trigger manual sync
POST   /api/v1/datasource/:id/pause         # Pause
POST   /api/v1/datasource/:id/resume        # Resume
```

### Logs
```
GET    /api/v1/datasource/:id/logs          # List sync logs
GET    /api/v1/datasource/logs/:log_id      # Get specific log
```

### Metadata
```
GET    /api/v1/datasource/types             # Available connectors
```

## PostgreSQL and MySQL data dictionary Wiki

`postgres_dictionary` and `mysql_dictionary` import catalog metadata only; they do not read business rows,
file/image fields, comments, or defaults, and do not accept arbitrary SQL. Use a dedicated Wiki-enabled
knowledge base and keep deletion sync enabled. Wiki generation runs asynchronously
after document import.

### Connection gate: the workspace SSRF allowlist only

There is no separate deployment policy file or environment variable for database
targets. The only egress control is the workspace `ssrf.whitelist` system setting
maintained under **Admin → Settings → Security** (the same allowlist used by the
HTTP SSRF machinery). For database connections, the SSRF allowlist matches only
the target's private IP. The port and database name are validated as connection
fields, but are not entries in the shared host/CIDR allowlist. The connector type
selects the database driver; the username and password are used for database login.

1. The `host` supplied in the data-source form must be a literal private IP
   (`10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, loopback/link-local are not
   accepted). DNS names and public addresses are rejected before any dial.
2. That host must match an `ssrf.whitelist` entry — an exact IP or a CIDR range.
   Whitelist changes take effect immediately; the `SSRF_WHITELIST_EXTRA`
   environment variable remains deployment-managed and is merged in as before.
3. The dialer is pinned to the approved `host:port`; driver-level redirects cannot
   escape the allowlist.

No other network-side restrictions exist: there is no tenant-scoped endpoint
registry, no table/column/relationship pre-approval, no TLS name pinning, and no
database-account/grant requirement. Table and column availability is discovered
live from the database catalog (only objects the account can `SELECT`), bounded to
500 tables and 200 columns per table. PostgreSQL system schemas (`pg_*`,
`information_schema`) and MySQL system databases (`mysql`, `sys`,
`information_schema`, `performance_schema`) are never exposed.

### Creating a source

With `SYSTEM_AES_KEY` configured, use `POST /api/v1/datasource` as a workspace
admin. Set `type` to `postgres_dictionary`, `mysql_dictionary`,
`postgres_database`, or `mysql_database`, and `config.credentials` to:

```json
{"host":"172.21.73.210","port":"5432","database":"mindBuilder",
 "username":"postgres","password":"<database-password>","ssl":"false"}
```

`ssl` is an optional `"true"`/`"false"` string driven by the UI SSL checkbox:

- `"false"` (default): plaintext connection.
- `"true"`: TLS is required. Traffic is encrypted with TLS 1.2+; because internal
  deployments commonly use self-signed certificates, the certificate chain and
  server name are not verified (equivalent to libpq `sslmode=require` /
  MySQL `skip-verify`).

The entered connection fields are encrypted at rest. Use
`GET /api/v1/datasource/{id}/resources` to list the tables discovered live, and
`PATCH /api/v1/datasource/{id}/sync-settings` with
`{"resource_ids":["pgdict:ai.tickets","pgdict:ai.products"]}` to select tables
(MySQL uses IDs such as `mysqldict:support.tickets`). An empty selection imports
nothing. No JOIN or foreign-key discovery is performed, so generated documents
contain no relationship section.

To retract a table, clear its selection and run a sync while the endpoint is still
reachable, then verify the generated Wiki pages were removed. If the source is
already unreachable, explicitly purge its imported knowledge or retire the
dedicated knowledge base: deleting the data source alone is not a purge.

## Business-row knowledge and read-only queries

`postgres_database` and `mysql_database` reuse the same SSRF gate, credential
encryption, scheduling, sync logs, and tenant boundaries. Create these in a
document/Wiki knowledge base, not an FAQ knowledge base. Business-row copies
inherit the target knowledge base's access policy, not the asking user's database
role. Only sync data appropriate for **every** reader of that knowledge base.
Binary/unsupported column types fail before row reads; inline image/file download
is not supported, and credential-like column names are rejected by a sensitive-name
denylist. The same denylist applies to read-only queries, including wildcard
expansion. This name-based safeguard cannot identify every sensitive field and
does not replace database permissions or an explicit data review.
Validation checks only columns referenced by the mapping, including the primary
key, update and deletion fields, templates, metadata and selected fields.
Unselected unsupported columns do not block synchronization.

Database connection fields are encrypted with the server process's
`SYSTEM_AES_KEY`, which must be the same 32-byte value used to save them.
If the key is missing, changed, or the ciphertext is damaged, resource listing
and configuration updates fail without overwriting the stored credentials.
Restore the original key on every server instance and restart them. If it cannot
be recovered, configure a stable key and explicitly replace the connection
credentials. Do not copy keys or credentials into logs or support requests.

In the UI, select sync tables and fields, choose a single-column primary key,
and optionally describe each selected field's business meaning. The UI generates
the document templates and stores the selections in `selected_columns` and
`column_descriptions`; existing custom templates remain editable. An explicit
confirmation switches a legacy mapping to field selection, replacing its title,
body, and metadata configuration after the changes are saved. Descriptions
for selected, non-sensitive columns are also provided in the live query schema
for tables authorized for querying. Query-only tables (sync disabled) have
their own field-semantics editor: a table description plus per-column
descriptions and `column_enums`, stored under `config.settings.query_mappings`
and exposed in the live query schema so the model generating read-only SQL can
interpret business meanings and code values.

Selected fields can optionally define `column_enums`, mapping each raw database
value to a business meaning, for example
`"column_enums":{"status":[{"value":"0","label":"Failed"},{"value":"1","label":"In progress"}]}`.
The synced body shows both the raw value and its matching label; unmatched and
NULL values are unchanged. Authorized query schemas expose these mappings so
agents can interpret values; SQL results themselves remain unmodified. An enum
change takes effect in copies on the next successful reconciliation or full sync.

Automatic sensitive-name detection is not a manual sensitivity classification
system. Administrators cannot yet add or override sensitive labels, and changing
field selection does not guarantee immediate removal of old copies or stop a
running sync. Do not select sensitive data or rely on this UI to purge it.

The API also accepts explicit `config.settings.mappings`, for example:

```json
{
  "mappings": [{
    "resource_id": "pgrow:ai.tickets",
    "primary_key": "id",
    "updated_at": "updated_at",
    "deleted_column": "is_deleted",
    "title_template": "Ticket {{.id}}",
    "body_template": "# {{.title}}\n\n{{.resolution}}",
    "metadata_columns": ["product_id"]
  }]
}
```

For row sources, `settings.query_enabled` and `settings.sync_enabled` independently
enable live queries and knowledge synchronization. At least one must remain
enabled. `settings.query_resource_ids` and `settings.sync_resource_ids` are
independent subsets of `config.resource_ids`; an explicitly empty list grants no
tables. Omitting these settings preserves the legacy behavior: both capabilities
use all selected tables. Mappings are required only for sync tables. A source
with synchronization disabled must have an empty `sync_schedule`; manual sync
is also rejected. Disabling sync does not purge previously imported documents.
An already running sync may still complete after synchronization is disabled.
Removing a sync table retracts its copies on the next successful sync.

Query-only row sources can configure business semantics without sync keys or
document templates. The editor's **Text2SQL business semantics** section saves
table purposes, field descriptions and raw-value enum meanings independently:

```json
{
  "query_enabled": true,
  "sync_enabled": false,
  "query_resource_ids": ["pgrow:ai.tickets"],
  "query_mappings": [{
    "resource_id": "pgrow:ai.tickets",
    "description": "Customer support tickets",
    "column_descriptions": {"status": "Ticket processing status"},
    "column_enums": {
      "status": [{"value": "0", "label": "Failed"}, {"value": "2", "label": "Successful"}]
    }
  }]
}
```

These settings describe already authorized, supported columns; they do not
grant table/column access. Query-specific meanings override matching legacy sync
meanings, with legacy descriptions retained when no query override exists.
Changing query semantics alone does not force sync reconciliation.

MySQL resource IDs start with `mysqlrow:` and include the selected database as the
schema portion. Templates use direct `{{.column}}` interpolation, not SQL; template
functions, pipelines and control flow are rejected. Referenced columns must exist
in the live catalog (verified before any business-row SELECT); `updated_at` is
optional, and without it each run scans and hashes all rows. Deletion sync is
mandatory; removing a source is not equivalent to deleting copies.

Row documents render `DATE` as `YYYY-MM-DD`; timezone-less `TIMESTAMP` and
MySQL `DATETIME` retain their wall-clock value without a timezone suffix.
PostgreSQL `timestamptz` and MySQL `TIMESTAMP` render in UTC. MySQL row sync
sets its read-only session timezone to UTC before reading, so server timezone
settings do not shift timestamps. `TIME` values retain the database value, and
NULL remains empty. MySQL zero dates cannot be represented reliably by the
driver and cause a sync error rather than being displayed as year 1.
The next successful sync after this rendering update performs a full
reconciliation to update changed documents. The optional update watermark still
requires a non-null timestamp that changes whenever the row changes; a
registration date or a `DATE` column should not be used as that watermark.

The UI previews mapped Markdown through `POST /api/v1/datasource/{id}/preview`
using transient `resource_ids` and `settings`, without saving settings or importing
documents. Previews require contributor-or-higher membership and durable audit
storage. Preview output is text, never executable HTML.

### Read-only guarantee

The knowledge connection can only read data. Write protection is enforced in two
layers, independently of the database account's grants (so a privileged account
such as `postgres`/`root` is accepted):

1. **Connection/transaction layer**: PostgreSQL sessions set
   `default_transaction_read_only=on`, and every MySQL/PostgreSQL business
   connection runs inside a driver-level read-only transaction. Any `INSERT`,
   `UPDATE`, `DELETE`, DDL or other write statement is rejected by the server.
2. **SQL parser layer**: the ad-hoc query console and Agent tool only accept the
   supported `SELECT` subset. Write statements, stored procedures, variables,
   `INTO OUTFILE` and other non-query forms are rejected before reaching the
   database. Unknown syntax/functions are rejected, not passed through.

Every query rechecks active workspace membership and knowledge-base access. API
keys, IM identities, and MCP endpoint identities are not web users and are denied.
`POST /api/v1/datasource/{id}/query` accepts `{"sql":"...","question":"..."}`; an
empty SQL returns the selected live schema. Executions require durable audit
storage and a nonempty business question. The executed SQL and row count are
audited in a separate `database_source` scope; result contents are not. Views are
treated as trusted administrator-authored objects; the engine does not rewrite or
certify view definitions, stored functions, or underlying row-security semantics,
and a view's backing tables do not become queryable unless separately selected.

Query results are bounded to 100 rows, 32 columns, 4 KiB per cell, and 64 KiB total;
the outer request times out after 10 seconds, with stricter driver/statement limits.
The mapped-row preview returns at most 20 documents without advancing the cursor.
These limits do not replace EXPLAIN cost/scan budgets or DBA-side resource controls.

The Agent tool is `query_database`, distinct from the existing internal-application
`database_query` tool. Omit the source ID to discover accessible sources within the
Agent's knowledge scope, request schema first, then submit SELECT with the user's
question/metric definition. The tool permits at most three SQL attempts per run
(initial plus two corrections); the ReAct model performs corrections rather than
a separate automatic repair service. Answers must include actual SQL, metric
definition, and truncation warnings. The UI also provides a read-only SQL console.

In the UI, enter a business question and press **Enter** (or **Generate SQL**);
**Shift+Enter** inserts a newline. Configure the knowledge base's summary model
first. This must be an active `KnowledgeQA` (chat/completion) model, not the
embedding model used to vectorize documents. The saved model type is checked
before initializing a chat client. If a chat model was registered with an
embedding-only upstream name, correct that model's name/endpoint in model
management as well; changing its local type does not add upstream capabilities.
`POST /api/v1/datasource/{id}/generate-sql` accepts `{"question":"..."}`
and returns `{"data":{"sql":"..."}}`. It supplies only the selected live catalog,
business field descriptions, enum meanings and the question to that model, never
connection credentials or business rows. Restricted sensitive column names are
excluded. Drafts are checked by the same SELECT parser and live table-scope gate,
without running the generated statement or EXPLAIN. Generation has a 90-second
timeout and requires an active source, query capability, web-user authorization
and durable request/completion audit records.

Review or edit the SQL, then select **Confirm and execute** to call the existing
query endpoint. Generation never automatically executes a business query. A
changed question, source or closed dialog discards pending responses and stale
drafts/results. Execution still revalidates the SQL, live catalog, read-only
transaction and query budgets; a generated draft is not an approval or a bypass.

### Text2SQL in ordinary knowledge-base chat

Ordinary web chat also discovers active, query-enabled database sources in the
selected whole knowledge bases, including sources with no synchronized documents.
After question understanding, the selected chat model uses live filtered schemas
and business semantics to choose between a live business query and the existing
document-answering route. Database questions automatically generate and execute
one supported read-only SELECT through the same authorization, audit and budget
checks; this does not change the separate console's manual confirmation flow.

The answer displays the actual executed SQL before a summary grounded in returned
rows, with empty results and truncation explicitly distinguished. A successful
database route skips document retrieval rather than treating missing documents
as missing business data. Planning/query errors are surfaced, not silently
replaced with document answers. There is no automatic SQL repair or multi-source
join in this flow. Generation and schema collection share a 90-second deadline;
execution keeps its stricter query timeout.

Automatic database access only applies to authenticated web users selecting
whole knowledge bases in their current workspace. File-only, tag-constrained,
cross-workspace and machine scopes are not expanded into database access.
Agent tool allowlists are unchanged; Agent mode still requires `query_database`.

Query schema discovery reports `columns` and `column_types` using the same
catalog type/generated-column rules as execution. Binary fields (such as
PostgreSQL `bytea` and MySQL BLOB), arrays, JSON, custom/unsupported types and
generated columns are not supplied to the SQL generator. `SELECT *` expands
only the supported, readable, non-sensitive columns; explicitly referencing an
excluded field is rejected, not silently removed from the submitted query.
This query-specific filtering does not change the sync field picker or mappings.
PostgreSQL catalog inspection tolerates the absence of `pg_attribute.attgenerated`
on pre-12 servers; on newer servers, generated columns remain excluded. Schema
discovery and the execution-time catalog recheck share this compatibility logic.

Operational limits are intentionally conservative: row sync is bounded to 10,000
active rows and 20,000 pending identities per source; failures retry by rescanning,
not by persisting source read positions. This is not a million-row streaming/CDC
implementation. Arbitrary custom sync SQL, native FAQ mapping, editable business
dictionary/few-shot management, approval-based high-risk query execution, CDC,
additional database engines and multi-database queries are not enabled. Expensive
queries are rejected rather than approved through an interactive bypass. A 100-row
import trial and user-configurable sharded sync are not implemented. Validate
capacity and database-specific behavior in an isolated staging environment before
deployment.

The connector unit suite runs without live database configuration. Optional
integration tests create their own disposable TLS PostgreSQL 14 cluster and
MariaDB 10.11 container; they require local PostgreSQL 14 binaries and Docker with
the MariaDB image available:

```bash
WEKNORA_TEST_ROWS_PG14=1 WEKNORA_TEST_MARIADB=1 \
  go test -count=1 ./internal/datasource/connector/dbdictionary
```

These fixtures cover mapped rows, previews, granted AI views, read-only
transaction enforcement, incremental/deletion behavior and guarded SQL. MariaDB
protocol compatibility tests are not a substitute for testing the deployment's
native MySQL version.

## Implementation Guide

### Adding a New Connector

1. **Create the connector package** in `internal/datasource/connector/<type>/`
   ```go
   // connector/<type>/client.go - API client
   // connector/<type>/connector.go - Implements Connector interface
   // connector/<type>/types.go - Type-specific models
   ```

2. **Implement the Connector interface**
   ```go
   type YourConnector struct {
       // fields
   }
   
   func (c *YourConnector) Type() string {
       return types.ConnectorTypeYourType
   }
   
   func (c *YourConnector) Validate(ctx, config) error {
       // Test connectivity and credentials
   }
   
   func (c *YourConnector) ListResources(ctx, config) ([]types.Resource, error) {
       // List available resources (documents, spaces, etc)
   }
   
   func (c *YourConnector) FetchAll(ctx, config, resourceIDs) ([]types.FetchedItem, error) {
       // Full sync - fetch all items from specified resources
   }
   
   func (c *YourConnector) FetchIncremental(ctx, config, cursor) ([]types.FetchedItem, *types.SyncCursor, error) {
       // Incremental sync - fetch only changed items since cursor
   }
   ```

3. **Register the connector** in the container (in container.go)
   ```go
   container.Provide(func() datasource.Connector {
       return yourconnector.NewConnector()
   })
   ```

4. **Add metadata** in `connector.go`
   ```go
   types.ConnectorTypeYourType: {
       Type: types.ConnectorTypeYourType,
       Name: "Your Platform",
       AuthType: "oauth2",
       // ...
   }
   ```

## Database Schema

### data_sources table
- Stores data source configurations
- Indexes: tenant_id, knowledge_base_id, type, status
- Encrypted config field (AES-256-GCM)

### sync_logs table
- Stores sync operation history
- Indexes: data_source_id, tenant_id, status, started_at
- Foreign key to data_sources with cascade delete

## Key Design Decisions

1. **Adapter Pattern**: Each connector is a separate implementation, easy to add new ones
2. **Async Task Queue**: Syncs are non-blocking, using asynq (or sync mode in Lite)
3. **Incremental Sync**: Supports cursor-based incremental syncs to minimize API calls
4. **Encryption**: API keys/tokens stored encrypted with AES-256-GCM
5. **Multi-tenant**: All operations are tenant-isolated
6. **Channel Tracking**: Knowledge.Channel field tracks data source type for origin tracking

## Feishu request pacing and rate-limit retries

Feishu export creation, export status polling, export downloads, and Wiki node
listing each use a separate request budget. Clients using the same API host and
App ID share these budgets within one backend process, including concurrent data
sources and task retries. Document tokens, export tickets, and query parameters
do not create additional budgets.

| Environment variable | Default | Behavior |
| --- | --- | --- |
| `FEISHU_API_REQUESTS_PER_MINUTE` | `80` | Positive integer; requests to each paced API are evenly spaced (750 ms by default), without accumulating burst capacity. |
| `FEISHU_RATE_LIMIT_RETRY_WAIT` | `10s` | Positive Go duration used when the response supplies no valid reset/retry hint. |
| `FEISHU_RATE_LIMIT_MAX_WAIT` | `5m` | Positive Go duration capping each cooldown, including response-header hints and the fallback. |
| `FEISHU_EXPORT_MAX_POLLS` | `30` | Positive integer bounding status polls of the same export task; API retries do not consume additional polls. |
| `FEISHU_EXPORT_POLL_INTERVAL` | `2s` | Positive Go duration between status polls while the export is still processing. |

Invalid values use the defaults. Other Feishu APIs retain their existing request
frequency, with reactive cooldowns scoped to the HTTP method and normalized API
path template. Document tokens, table IDs, sheet ranges, and query parameters do
not split a known API's cooldown. Media downloads, file downloads, docx blocks,
raw content, bitable fields/record searches, sheet values, folder metadata, Wiki
space listing, and Wiki node lookup use independent cooldowns. Unknown endpoints
use their service/version/resource prefix. Check the application's actual API
quotas before increasing the configured budget.

JSON requests retry HTTP 429 and HTTP 400/200 responses containing Feishu error
code `99991400`. Downloads retry HTTP 429 and HTTP 400 with that error code.
The wait is the longer valid value from `x-ogw-ratelimit-reset` and `Retry-After`;
`Retry-After` also accepts an HTTP date. All hints are clamped to the configured
maximum so an unreasonable gateway header cannot indefinitely block later syncs.
Without a valid hint, a rate-limit response imposes a 10-second cooldown by
default. The three retries add a nominal 30 seconds of cooldown; shared pacing
or further rate-limit responses from other clients can extend the total wait.
This replaces the original 2/4/8-second backoff with a shared cooldown scoped
to the affected API.
Only callers of the same API share that cooldown. Requests retain the existing
limit of three retries. Even when retries are exhausted, subsequent documents and other
clients sharing that API wait for the cooldown. Waiting honors task cancellation.
Ordinary permission/validation errors still fail immediately, and download error
bodies retain their existing size bounds.

Export polling uses a bounded number of polls rather than a 60-second wall-clock
deadline. Shared pacing and cooldown waits therefore do not cause false export
timeouts or create replacement tasks within the operation. With the defaults,
an export that remains processing is checked up to 30 times, with 2 seconds
between polls. The caller's context bounds total elapsed time, including waits
and retries. Exhausting the poll budget retains the `feishu_timeout` failure
classification. Tokens are checked again after gate waits; requests needing a
token refresh rejoin the gate afterwards, so both JSON requests and downloads
remain paced and honor any cooldown imposed during the refresh.

These budgets are process-local. Multiple backend instances or other applications
using the same Feishu credentials may still hit the upstream quota; configure
their combined traffic accordingly.

## Future Enhancements

1. **Webhook Support**: Real-time push from platforms that support webhooks
2. **Conflict Resolution**: Advanced merge/conflict strategies for overlapping content
3. **Rate Limiting**: Extend request pacing to other connectors and coordinate quotas across backend instances
4. **Scheduling**: Full cron scheduler with time zone support
5. **Monitoring**: Metrics, alerting, and sync health dashboards
6. **Filtering**: User-defined filters for selective syncing (by title, date, tags, etc)
7. **Transformation**: Content transformation pipelines (e.g., extract tables, summarize)
8. **Deduplication**: Smart deduplication across multiple sources

## Testing

The framework is designed to be testable:
- Mock connectors can be created for testing
- No external dependencies required for core logic
- Database operations isolated and mockable

## Error Handling

All operations return detailed error information:
- Connection failures are captured and status updated
- Partial failures are logged (some items succeed, some fail)
- Error messages stored in DataSource for user troubleshooting
