package dbdictionary

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Tencent/WeKnora/internal/types"
)

func rowTestConfig(t *testing.T, m RowMapping) *types.DataSourceConfig {
	t.Helper()
	raw, err := json.Marshal(RowSettings{Mappings: []RowMapping{m}, PageSize: 10, MaxRows: 100, ReconcileInterval: 60})
	if err != nil {
		t.Fatal(err)
	}
	var settings map[string]any
	if err := json.Unmarshal(raw, &settings); err != nil {
		t.Fatal(err)
	}
	return &types.DataSourceConfig{Type: types.ConnectorTypePostgresDatabase,
		Credentials: map[string]any{
			"host": "10.0.0.20", "port": "5432", "database": "support",
			"username": "reader", "password": "test",
		},
		ResourceIDs: []string{m.ResourceID}, Settings: settings}
}

func testRowMapping() RowMapping {
	return RowMapping{ResourceID: "pgrow:public.docs", PrimaryKey: "id", UpdatedAt: "updated", DeletedColumn: "deleted",
		TitleTemplate: "{{title}}", BodyTemplate: "# {{.title}}\n\n{{body}}", MetadataColumns: []string{"id"}}
}

func TestRowSettingsRejectUnsafeInputs(t *testing.T) {
	cfg := rowTestConfig(t, testRowMapping())
	settings, err := parseRowSettings(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateRowMappings("pgrow:", settings); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		edit func(*RowMapping)
	}{
		{"sensitive column", func(m *RowMapping) { m.BodyTemplate = "{{password}}" }},
		{"sensitive key", func(m *RowMapping) { m.PrimaryKey = "password" }},
		{"template execution", func(m *RowMapping) { m.BodyTemplate = "{{printf \"%s\" .body}}" }},
		{"allocation builtin", func(m *RowMapping) { m.TitleTemplate = `{{printf "%1000000000s" .title}}` }},
		{"template pipeline", func(m *RowMapping) { m.BodyTemplate = `{{.body | printf "%s"}}` }},
		{"template builtin", func(m *RowMapping) { m.BodyTemplate = `{{index . "body"}}` }},
		{"template control flow", func(m *RowMapping) { m.BodyTemplate = `{{range .body}}{{.}}{{end}}` }},
		{"SQL expression key", func(m *RowMapping) { m.PrimaryKey = "id;DROP TABLE docs" }},
		{"foreign resource prefix", func(m *RowMapping) { m.ResourceID = "mysqlrow:public.docs" }},
		{"duplicate selected field", func(m *RowMapping) { m.SelectedColumns = []string{"body", "body"} }},
		{"sensitive selected field", func(m *RowMapping) { m.SelectedColumns = []string{"password"} }},
		{"unselected description", func(m *RowMapping) { m.ColumnDescriptions = map[string]string{"body": "Body"} }},
		{"oversized description", func(m *RowMapping) {
			m.SelectedColumns = []string{"body"}
			m.ColumnDescriptions = map[string]string{"body": strings.Repeat("字", 342)}
		}},
		{"description template", func(m *RowMapping) {
			m.SelectedColumns = []string{"body"}
			m.ColumnDescriptions = map[string]string{"body": "{{password}}"}
		}},
	}
	m := testRowMapping()
	m.SelectedColumns = []string{"body"}
	m.ColumnDescriptions = map[string]string{"body": "Customer issue"}
	if err := validateRowMappings("pgrow:", RowSettings{Mappings: []RowMapping{m}}); err != nil {
		t.Fatalf("valid field selection: %v", err)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := testRowMapping()
			tc.edit(&m)
			if err := validateRowMappings("pgrow:", RowSettings{Mappings: []RowMapping{m}}); err == nil {
				t.Fatal("expected invalid settings")
			}
		})
	}
	for key, value := range map[string]any{"page_size": 101, "max_rows": rowStateLimit + 1, "query": "SELECT 1", "attachments": true} {
		cfg := rowTestConfig(t, testRowMapping())
		cfg.Settings[key] = value
		if _, err := parseRowSettings(cfg); err == nil {
			t.Errorf("accepted %s", key)
		}
	}
	cfg.Settings = nil
	settings, err = parseRowSettings(cfg)
	if err != nil {
		t.Fatalf("credentials/list flow must allow empty settings: %v", err)
	}
	if err := validateRowMappings("pgrow:", settings); err != nil {
		t.Fatalf("empty mappings must validate: %v", err)
	}
}

func TestDatabaseCapabilityScopes(t *testing.T) {
	cfg := &types.DataSourceConfig{
		Type:        types.ConnectorTypePostgresDatabase,
		ResourceIDs: []string{"pgrow:public.orders", "pgrow:public.docs"},
		Settings:    map[string]any{},
	}

	query, err := DatabaseScope(cfg, true)
	if err != nil || len(query) != 2 {
		t.Fatalf("legacy query scope: %v, %v", query, err)
	}
	sync, err := DatabaseScope(cfg, false)
	if err != nil || len(sync) != 2 {
		t.Fatalf("legacy sync scope: %v, %v", sync, err)
	}
	cfg.Settings["query_resource_ids"] = []string{"pgrow:public.orders"}
	cfg.Settings["sync_resource_ids"] = []string{"pgrow:public.docs"}
	query, err = DatabaseScope(cfg, true)
	if err != nil || len(query) != 1 || query[0] != "pgrow:public.orders" {
		t.Fatalf("query scope: %v, %v", query, err)
	}
	sync, err = DatabaseScope(cfg, false)
	if err != nil || len(sync) != 1 || sync[0] != "pgrow:public.docs" {
		t.Fatalf("sync scope: %v, %v", sync, err)
	}
	cfg.Settings["query_resource_ids"] = []string{}
	query, err = DatabaseScope(cfg, true)
	if err != nil || len(query) != 0 {
		t.Fatalf("empty query scope expanded: %v, %v", query, err)
	}
	for _, invalid := range []any{nil, []string{"pgrow:public.other"}, []string{"pgrow:public.orders", "pgrow:public.orders"}} {
		cfg.Settings["query_resource_ids"] = invalid
		if _, err := DatabaseScope(cfg, true); err == nil {
			t.Fatalf("accepted invalid query scope: %v", invalid)
		}
	}
	cfg.Settings["query_enabled"] = false
	if _, err := DatabaseScope(cfg, true); !errors.Is(err, ErrCapabilityDisabled) {
		t.Fatalf("expected disabled query: %v", err)
	}
	cfg.Settings["sync_enabled"] = false
	if _, err := DatabaseScope(cfg, false); err == nil {
		t.Fatal("accepted both capabilities disabled")
	}
}

func TestQueryOnlySemanticsValidation(t *testing.T) {
	mapping := QueryMapping{
		ResourceID: "pgrow:public.orders", Description: "Customer orders",
		ColumnDescriptions: map[string]string{"status": "Order status"},
		ColumnEnums:        map[string][]ColumnEnum{"status": {{Value: "0", Label: "Failed"}, {Value: "2", Label: "Successful"}}},
	}
	cfg := &types.DataSourceConfig{Settings: map[string]any{
		"sync_enabled": false, "query_mappings": []QueryMapping{mapping},
	}}
	settings, err := parseRowSettings(cfg)
	if err != nil || len(settings.QueryMappings) != 1 || len(settings.Mappings) != 0 {
		t.Fatalf("query-only semantics without sync templates: %+v, %v", settings, err)
	}
	for _, tc := range []struct {
		name string
		edit func(*QueryMapping)
	}{
		{"missing resource", func(m *QueryMapping) { m.ResourceID = "" }},
		{"oversized table description", func(m *QueryMapping) { m.Description = strings.Repeat("x", 1025) }},
		{"table template", func(m *QueryMapping) { m.Description = "{{password}}" }},
		{"oversized column description", func(m *QueryMapping) { m.ColumnDescriptions = map[string]string{"status": strings.Repeat("x", 1025)} }},
		{"invalid identifier", func(m *QueryMapping) { m.ColumnDescriptions = map[string]string{"status; DROP TABLE orders": "Status"} }},
		{"sensitive field", func(m *QueryMapping) { m.ColumnDescriptions = map[string]string{"password": "Secret"} }},
		{"duplicate enum", func(m *QueryMapping) {
			m.ColumnEnums = map[string][]ColumnEnum{"status": {{Value: "0", Label: "Failed"}, {Value: "0", Label: "Other"}}}
		}},
		{"sensitive enum", func(m *QueryMapping) {
			m.ColumnEnums = map[string][]ColumnEnum{"password": {{Value: "0", Label: "Secret"}}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			invalid := mapping
			tc.edit(&invalid)
			cfg.Settings["query_mappings"] = []QueryMapping{invalid}
			if _, err := parseRowSettings(cfg); err == nil {
				t.Fatal("accepted invalid query semantics")
			}
		})
	}
	cfg.Settings["query_mappings"] = []QueryMapping{mapping, mapping}
	if _, err := parseRowSettings(cfg); err == nil {
		t.Fatal("accepted duplicate query table semantics")
	}
}

func TestRowRenderIdentityHashAndLogicalDeletion(t *testing.T) {
	m := testRowMapping()
	values := map[string]any{"id": int64(42), "title": "Title", "body": "Hello", "updated": time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), "deleted": false}
	item, hash, err := renderRow(m, values, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if item.Title != "Title" || string(item.Content) != "# Title\n\nHello" || item.Metadata["id"] != "42" ||
		item.SourceResourceID != m.ResourceID || !strings.HasPrefix(item.ExternalID, m.ResourceID+":row:") {
		t.Fatalf("bad rendered item: %#v", item)
	}
	values["updated"] = values["updated"].(time.Time).Add(time.Hour)
	next, sameHash, err := renderRow(m, values, nil, false)
	if err != nil || sameHash != hash || next.ExternalID != item.ExternalID {
		t.Fatal("timestamp-only edit should preserve content hash and identity")
	}
	values["body"] = "Changed"
	_, changedHash, _ := renderRow(m, values, nil, false)
	if changedHash == hash {
		t.Fatal("body edit must change hash")
	}
	values["deleted"] = true
	deleted, deletionHash, err := renderRow(m, values, nil, false)
	if err != nil || !deleted.IsDeleted || deletionHash == changedHash {
		t.Fatal("logical deletion must change hash")
	}
	values["id"] = nil
	if _, _, err := renderRow(m, values, nil, false); err == nil {
		t.Fatal("accepted null key")
	}
	values["id"] = float64(42)
	if _, _, err := renderRow(m, values, nil, false); err == nil {
		t.Fatal("accepted floating point key")
	}
	values["id"] = int64(42)
	values["body"] = strings.Repeat("x", rowValueLimit+1)
	if _, _, err := renderRow(m, values, nil, false); err == nil {
		t.Fatal("accepted oversized value")
	}
	values["body"] = strings.Repeat("x", rowValueLimit)
	m.BodyTemplate = strings.Repeat("{{body}}", 5)
	if _, _, err := renderRow(m, values, nil, false); err == nil {
		t.Fatal("accepted template amplification beyond the document bound")
	}
}

func TestRowEnumRenderingAndValidation(t *testing.T) {
	m := testRowMapping()
	m.SelectedColumns = []string{"body"}
	m.ColumnEnums = map[string][]ColumnEnum{"body": {{Value: "0", Label: "Failed"}, {Value: "1", Label: "In progress"}}}
	if err := validateRowMappings("pgrow:", RowSettings{Mappings: []RowMapping{m}}); err != nil {
		t.Fatal(err)
	}
	values := map[string]any{"id": int64(42), "title": "Title", "body": int64(0),
		"updated": time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), "deleted": false}
	item, originalHash, err := renderRow(m, values, nil, false)
	if err != nil || string(item.Content) != "# Title\n\n0 (Failed)" {
		t.Fatalf("enum render: %q, %v", item.Content, err)
	}
	m.ColumnEnums["body"][0].Label = "Failure"
	item, changedHash, err := renderRow(m, values, nil, false)
	if err != nil || string(item.Content) != "# Title\n\n0 (Failure)" || changedHash == originalHash {
		t.Fatalf("enum label change not reflected: %q %v", item.Content, err)
	}
	values["body"] = int64(2)
	item, _, err = renderRow(m, values, nil, false)
	if err != nil || string(item.Content) != "# Title\n\n2" {
		t.Fatalf("unknown enum: %q, %v", item.Content, err)
	}
	values["body"] = nil
	item, _, err = renderRow(m, values, nil, false)
	if err != nil || string(item.Content) != "# Title\n\n" {
		t.Fatalf("null enum: %q, %v", item.Content, err)
	}
	for _, entries := range [][]ColumnEnum{
		{{Value: "", Label: "Empty"}},
		{{Value: "0", Label: ""}},
		{{Value: "0", Label: "A"}, {Value: "0", Label: "B"}},
		{{Value: strings.Repeat("x", 257), Label: "A"}},
		{{Value: "0", Label: strings.Repeat("字", 342)}},
	} {
		m.ColumnEnums["body"] = entries
		if err := validateRowMappings("pgrow:", RowSettings{Mappings: []RowMapping{m}}); err == nil {
			t.Fatalf("accepted invalid enums: %#v", entries)
		}
	}
	m.ColumnEnums = map[string][]ColumnEnum{"password": {{Value: "0", Label: "A"}}}
	if err := validateRowMappings("pgrow:", RowSettings{Mappings: []RowMapping{m}}); err == nil {
		t.Fatal("accepted enum for unselected sensitive field")
	}
}

func TestRowTemporalRendering(t *testing.T) {
	stamp := time.Date(2026, 3, 1, 0, 30, 45, 123000000, time.FixedZone("UTC+8", 8*60*60))
	m := RowMapping{ResourceID: "pgrow:public.docs", PrimaryKey: "id",
		TitleTemplate: "{{.id}}", BodyTemplate: "{{.day}}|{{.wall}}|{{.instant}}|{{.clock}}|{{.empty}}",
		MetadataColumns: []string{"day"}}
	values := map[string]any{"id": int64(1), "day": stamp, "wall": stamp, "instant": stamp, "clock": []byte("23:59:59.12"), "empty": nil}
	kinds := map[string]string{"day": "date", "wall": "timestamp", "instant": "timestamptz", "clock": "time", "empty": "date"}
	item, _, err := renderRow(m, values, kinds, false)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(item.Content), "2026-03-01|2026-03-01T00:30:45.123|2026-02-28T16:30:45.123Z|23:59:59.12|"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if item.Metadata["day"] != "2026-03-01" {
		t.Fatalf("unexpected date metadata: %q", item.Metadata["day"])
	}
	kinds["wall"] = "datetime"
	kinds["instant"] = "timestamp"
	item, _, err = renderRow(m, values, kinds, true)
	if err != nil || string(item.Content) != "2026-03-01|2026-03-01T00:30:45.123|2026-02-28T16:30:45.123Z|23:59:59.12|" {
		t.Fatalf("MySQL temporal values: %q %v", item.Content, err)
	}
	values["day"] = time.Time{}
	if _, _, err := renderRow(m, values, kinds, true); err == nil {
		t.Fatal("MySQL zero date must fail instead of being rendered as year 1")
	}
}

func TestRowKeysetQuery(t *testing.T) {
	m := testRowMapping()
	table := table{Schema: "public", Name: "docs", Columns: []string{"body", "id", "updated"}}
	stamp := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, mysql := range []bool{false, true} {
		c := &Connector{kind: types.ConnectorTypePostgresDatabase}
		if mysql {
			c.kind = types.ConnectorTypeMySQLDatabase
		}
		query, args := c.rowQuery(table, m, stamp, rowPosition{Key: int64(7), Timestamp: stamp}, 10)
		if strings.Contains(query, "*") || strings.Contains(query, "OFFSET") || len(args) != 4 ||
			args[3] != int64(7) || !strings.HasSuffix(query, "LIMIT 10") {
			t.Fatalf("unsafe or incomplete query: %q %#v", query, args)
		}
		if mysql {
			if !strings.Contains(query, "`updated`>=?") || !strings.Contains(query, "ORDER BY `updated`, `id`") {
				t.Fatal(query)
			}
		} else if !strings.Contains(query, `"updated">=$1`) || !strings.Contains(query, `"id">$4`) {
			t.Fatal(query)
		}
		query, args = c.rowQuery(table, m, time.Time{}, rowPosition{Key: int64(7)}, 1000)
		if len(args) != 1 || strings.Contains(query, "ORDER BY \"updated\"") || !strings.HasSuffix(query, "LIMIT 100") {
			t.Fatalf("full scan must keyset only on key: %s", query)
		}
	}
}

func TestPendingRowsCursorPreservesRetryAndRevocationBaseline(t *testing.T) {
	original := rowCursor(rowSyncState{Version: 1, ConfigHash: "old", Reconciled: time.Now(),
		Records:    map[string]rowRecord{"old": {Resource: "table", Hash: "hash"}},
		Watermarks: map[string]time.Time{"table": time.Now()}}, time.Now())
	pending, err := PendingRowsCursor(original, []types.FetchedItem{
		{ExternalID: "new", SourceResourceID: "table"},
		{ExternalID: "old", SourceResourceID: "table", IsDeleted: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	state, err := rowState(pending)
	if err != nil || len(state.Records) != 2 || !state.Reconciled.IsZero() || state.ConfigHash != "" {
		t.Fatalf("pending cursor must force retry and retain both identities: %#v %v", state, err)
	}
	old, _ := rowState(original)
	if len(old.Records) != 1 || old.ConfigHash != "old" {
		t.Fatal("pending cursor mutated durable input baseline")
	}
	raw, _ := json.Marshal(pending)
	var roundTrip types.SyncCursor
	if err := json.Unmarshal(raw, &roundTrip); err != nil {
		t.Fatal(err)
	}
	reloaded, err := rowState(&roundTrip)
	if err != nil || len(reloaded.Records) != 2 {
		t.Fatal("cursor must survive repository JSON serialization")
	}
}

func TestPendingRowsCursorAllowsBoundedIdentityTurnover(t *testing.T) {
	records := map[string]rowRecord{}
	for i := 0; i < rowStateLimit; i++ {
		records[strconv.Itoa(i)] = rowRecord{Resource: "table"}
	}
	prior := rowCursor(rowSyncState{Version: 1, Records: records, Watermarks: map[string]time.Time{}}, time.Time{})
	pending, err := PendingRowsCursor(prior, []types.FetchedItem{{ExternalID: "replacement", SourceResourceID: "table"}})
	if err != nil {
		t.Fatal(err)
	}
	state, err := rowState(pending)
	if err != nil || len(state.Records) != rowStateLimit+1 {
		t.Fatalf("pending reconciliation must retain old and replacement identities: %v", err)
	}
	for i := rowStateLimit; i < rowPendingLimit; i++ {
		records[strconv.Itoa(i)] = rowRecord{Resource: "table"}
	}
	if _, err := PendingRowsCursor(prior, []types.FetchedItem{{ExternalID: "overflow", SourceResourceID: "table"}}); err == nil {
		t.Fatal("pending identity cap must remain bounded")
	}
}

func rowMockTx(t *testing.T) (*sql.Tx, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectBegin()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = tx.Rollback()
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Error(err)
		}
		_ = db.Close()
	})
	return tx, mock
}

func TestRowCatalogRejectsBinaryBeforeBusinessValueQuery(t *testing.T) {
	c := &Connector{kind: types.ConnectorTypePostgresDatabase}
	tx, mock := rowMockTx(t)
	mock.ExpectQuery("SELECT a.attname::text").WithArgs("public", "docs").
		WillReturnRows(sqlmock.NewRows([]string{"attname", "typname"}).AddRow("id", "int8").AddRow("body", "bytea"))
	m := RowMapping{PrimaryKey: "id", BodyTemplate: "{{.body}}"}
	_, err := c.inspectRowColumns(context.Background(), tx, table{Schema: "public", Name: "docs", Columns: []string{"id", "body"}}, m)
	if err == nil || !strings.Contains(err.Error(), `"body"`) || !strings.Contains(err.Error(), `"bytea"`) {
		t.Fatal("binary column must fail catalog inspection")
	}
	mock.ExpectRollback()
}

func TestRowCatalogIgnoresUnselectedUnsupportedColumns(t *testing.T) {
	c := &Connector{kind: types.ConnectorTypePostgresDatabase}
	tx, mock := rowMockTx(t)
	mock.ExpectQuery("SELECT a.attname::text").WithArgs("public", "docs").
		WillReturnRows(sqlmock.NewRows([]string{"attname", "typname"}).
			AddRow("id", "int8").AddRow("title", "text").AddRow("payload", "bytea"))
	mock.ExpectQuery("SELECT MIN\\(a.attname::text\\), COUNT").
		WithArgs("public", "docs").
		WillReturnRows(sqlmock.NewRows([]string{"name", "count"}).AddRow("id", 1))
	m := RowMapping{PrimaryKey: "id", BodyTemplate: "{{.title}}", SelectedColumns: []string{"title"}}
	_, err := c.inspectRowColumns(context.Background(), tx,
		table{Schema: "public", Name: "docs", Columns: []string{"id", "title", "payload"}}, m)
	if err != nil {
		t.Fatalf("unselected binary column blocked mapping: %v", err)
	}
	mock.ExpectRollback()
}

func TestRowCatalogReportsMissingMappedColumn(t *testing.T) {
	c := &Connector{kind: types.ConnectorTypePostgresDatabase}
	tx, mock := rowMockTx(t)
	mock.ExpectQuery("SELECT a.attname::text").WithArgs("public", "docs").
		WillReturnRows(sqlmock.NewRows([]string{"attname", "typname"}).AddRow("id", "int8"))
	_, err := c.inspectRowColumns(context.Background(), tx, table{Schema: "public", Name: "docs"},
		RowMapping{PrimaryKey: "id", BodyTemplate: "{{.title}}"})
	if err == nil || !strings.Contains(err.Error(), `"title"`) || !strings.Contains(err.Error(), "missing or not readable") {
		t.Fatalf("expected missing mapped column error, got %v", err)
	}
	mock.ExpectRollback()
}

func TestRowCatalogRequiresSinglePrimaryKey(t *testing.T) {
	for _, count := range []int{1, 2} {
		t.Run(string(rune('0'+count)), func(t *testing.T) {
			c := &Connector{kind: types.ConnectorTypeMySQLDatabase}
			tx, mock := rowMockTx(t)
			mock.ExpectQuery(regexp.QuoteMeta(mysqlColumns)).
				WithArgs("app", "app", "docs", "docs", "body", "id").
				WillReturnRows(sqlmock.NewRows([]string{"COLUMN_NAME", "DATA_TYPE"}).AddRow("id", "bigint").AddRow("body", "text"))
			mock.ExpectQuery("SELECT MIN\\(COLUMN_NAME\\), COUNT").
				WithArgs("app", "docs").
				WillReturnRows(sqlmock.NewRows([]string{"name", "count"}).AddRow("id", count))
			_, err := c.inspectRowColumns(context.Background(), tx,
				table{Schema: "app", Name: "docs", Columns: []string{"id", "body"}}, RowMapping{PrimaryKey: "id", BodyTemplate: "{{.body}}"})
			if (err != nil) != (count != 1) {
				t.Fatalf("count=%d error=%v", count, err)
			}
			mock.ExpectRollback()
		})
	}
}
