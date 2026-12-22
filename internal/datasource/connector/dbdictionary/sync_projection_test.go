package dbdictionary

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func TestSelectedJSONText(t *testing.T) {
	for _, tc := range []struct {
		name   string
		value  any
		want   string
		failed bool
	}{
		{"products stay paired", `[{"name":"A","reason":"R1","url":"https://example.test/a","image":32},{"name":"B","reason":"R2","url":"https://example.test/b","image":null},{"name":"C","reason":"R3"}]`,
			`[{"name":"A","reason":"R1","url":"https://example.test/a"},{"name":"B","reason":"R2","url":"https://example.test/b"},{"name":"C","reason":"R3"}]`, false},
		{"precision", []byte(`{"name":9007199254740993,"reason":null,"image":32}`), `{"name":9007199254740993,"reason":null}`, false},
		{"SQL null", nil, "", false},
		{"JSON null", "null", "null", false},
		{"empty array", "[]", "[]", false},
		{"missing keys keep positions", `[{},{"image":32},{"name":"C"}]`, `[{},{},{"name":"C"}]`, false},
		{"invalid JSON", `{"name":`, "", true},
		{"non-object item", `[{"name":"A"},1]`, "", true},
		{"null item", `[null]`, "", true},
		{"scalar root", `"product"`, "", true},
		{"nested selected key", `{"name":{"hidden":"value"}}`, "", true},
		{"oversized JSON", `{"name":"` + strings.Repeat("x", rowValueLimit) + `"}`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := selectedJSONText(tc.value, []string{"name", "url", "reason"})
			if tc.failed {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.want, got)
			}
		})
	}
}

func TestSelectedJSONPaths(t *testing.T) {
	for _, tc := range []struct {
		name, value, want string
		keys              []string
	}{
		{"nested objects and arrays",
			`{"account":{"address":{"city":"Shanghai","street":"hidden"}},"orders":[{"sku":"A","options":{"colors":["red","blue"],"extra":"hidden"}},{"sku":"B","options":{"colors":[]}},{"other":1},null],"enabled":true}`,
			`{"account":{"address":{"city":"Shanghai"}},"orders":[{"sku":"A","options":{"colors":["red","blue"]}},{"sku":"B","options":{"colors":[]}}, {},null],"enabled":true}`,
			[]string{"/account/address/city", "/orders/sku", "/orders/options/colors", "/enabled"}},
		{"scalar arrays", `["A",2,true,null,["B",3]]`, `["A",2,true,null,["B",3]]`, []string{"$"}},
		{"root scalar", `9007199254740993`, `9007199254740993`, []string{"$"}},
		{"nested object arrays",
			`[[{"code":"A","extra":1}],[],null,[{"extra":2}]]`, `[[{"code":"A"}],[],null,[{}]]`, []string{"/code"}},
		{"escaped and unicode keys",
			`{"设备":{"型号":"X","other":1},"a/b":{"~key":2},"":{"value":true},"labels":["A","B"]}`,
			`{"设备":{"型号":"X"},"a/b":{"~key":2},"":{"value":true},"labels":["A","B"]}`,
			[]string{"/设备/型号", "/a~1b/~0key", "//value", "/labels"}},
		{"nullable branch", `{"account":null,"orders":[]}`, `{"account":null,"orders":[]}`, []string{"/account/name", "/orders/sku"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := selectedJSONText([]byte(tc.value), tc.keys)
			require.NoError(t, err)
			require.JSONEq(t, tc.want, got)
			if strings.Contains(tc.value, "9007199254740993") {
				require.Equal(t, tc.want, got)
			}
		})
	}
	for _, tc := range []struct {
		value string
		keys  []string
	}{
		{`{"items":[{},7]}`, []string{"/items/id"}},
		{`{"items":[{"id":1,"private":"hidden"}]}`, []string{"/items"}},
		{`{"nested":{"id":1}}`, []string{"$"}},
		{`{"items":"changed-to-scalar"}`, []string{"/items/id"}},
		{strings.Repeat("[", 33) + "0" + strings.Repeat("]", 33), []string{"$"}},
		{"[" + strings.Repeat("0,", 10000) + "0]", []string{"$"}},
	} {
		_, err := selectedJSONText(tc.value, tc.keys)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "hidden")
		require.NotContains(t, err.Error(), "changed-to-scalar")
	}
}

func TestJSONPathMappingValidation(t *testing.T) {
	for _, keys := range [][]string{
		{"/profile/city", "/items/code", "/设备/名称"}, {"$"}, {"legacy", "/nested/value"},
	} {
		require.NoError(t, validateJSONKeys(map[string][]string{"payload": keys}, nil, []string{"payload"}))
	}
	for _, keys := range [][]string{
		{"/a", "/a/b"}, {"name", "/name"}, {"$", "/a"}, {"/a~2b"},
		{"/nested/api_token"}, {"/nested/password/name"}, {"/a\x00b"},
		{"/" + strings.Repeat("a/", 12) + "a"},
	} {
		require.Error(t, validateJSONKeys(map[string][]string{"payload": keys}, nil, []string{"payload"}))
	}
}

func TestRenderSelectedJSONPaths(t *testing.T) {
	m := RowMapping{
		ResourceID: "pgrow:ops.events", PrimaryKey: "id", TitleTemplate: "{{id}}",
		BodyTemplate: "{{payload}}", MetadataColumns: []string{"payload"},
		JSONKeys: map[string][]string{"payload": {"/groups/members/code", "/groups/tags"}},
	}
	item, _, err := renderRow(m, map[string]any{
		"id": int64(1), "payload": `{"groups":[{"members":[{"code":"A","private":"hidden"}],"tags":["X"]}]}`,
	}, map[string]string{"id": "int8", "payload": "jsonb"}, false)
	require.NoError(t, err)
	require.JSONEq(t, `{"groups":[{"members":[{"code":"A"}],"tags":["X"]}]}`, item.Metadata["payload"])
	require.NotContains(t, string(item.Content), "hidden")
}

func TestSelectedJSONMappingValidation(t *testing.T) {
	m := RowMapping{
		ResourceID: "pgrow:public.docs", PrimaryKey: "id",
		TitleTemplate: "{{id}}", BodyTemplate: "{{details}}",
		SelectedColumns: []string{"details"}, JSONKeys: map[string][]string{"details": {"name", "reason"}},
		JSONKeyDescriptions: map[string]map[string]string{"details": {"reason": "Recommendation reason"}},
	}
	require.NoError(t, validateRowMappings("pgrow:", RowSettings{Mappings: []RowMapping{m}}))
	settings, err := parseRowSettings(rowTestConfig(t, m))
	require.NoError(t, err)
	require.Equal(t, m.JSONKeys, settings.Mappings[0].JSONKeys)
	require.Equal(t, m.JSONKeyDescriptions, settings.Mappings[0].JSONKeyDescriptions)
	for _, keys := range [][]string{nil, {}, {"name", "name"}, {"name;SELECT"}, {"nested.key"}, {"access_token"}, {strings.Repeat("x", 64)}} {
		m.JSONKeys = map[string][]string{"details": keys}
		require.Error(t, validateRowMappings("pgrow:", RowSettings{Mappings: []RowMapping{m}}))
	}
	m.JSONKeys = map[string][]string{"unmapped": {"name"}}
	require.Error(t, validateRowMappings("pgrow:", RowSettings{Mappings: []RowMapping{m}}))
	m.JSONKeys = map[string][]string{"details": {"name"}}
	m.JSONKeyDescriptions = map[string]map[string]string{"details": {"name": "{{secret}}"}}
	require.Error(t, validateRowMappings("pgrow:", RowSettings{Mappings: []RowMapping{m}}))
}

func TestRenderSelectedJSONFiltersBodyAndMetadata(t *testing.T) {
	m := RowMapping{
		ResourceID: "pgrow:public.docs", PrimaryKey: "id",
		TitleTemplate: "{{id}}", BodyTemplate: "{{details}}", MetadataColumns: []string{"details"},
		JSONKeys:            map[string][]string{"details": {"name", "reason"}},
		JSONKeyDescriptions: map[string]map[string]string{"details": {"reason": "Recommendation reason"}},
	}
	values := map[string]any{"id": int64(1), "details": `[{"name":"A","reason":"R1","image":"private-value"}]`}
	kinds := map[string]string{"id": "int8", "details": "json"}
	item, hash, err := renderRow(m, values, kinds, false)
	require.NoError(t, err)
	require.Contains(t, string(item.Content), `[{"name":"A","reason":"R1"}]`)
	require.Contains(t, string(item.Content), "Recommendation reason")
	require.NotContains(t, string(item.Content), "private-value")
	require.NotContains(t, item.Metadata["details"], "image")
	values["details"] = `[{"name":"A","reason":"R1","image":"changed-unselected-value"}]`
	_, same, err := renderRow(m, values, kinds, false)
	require.NoError(t, err)
	require.Equal(t, hash, same)
	values["details"] = `[{"name":"A","reason":"changed"}]`
	_, changed, err := renderRow(m, values, kinds, false)
	require.NoError(t, err)
	require.NotEqual(t, hash, changed)
	values["details"] = `[{"name":"A"},false]`
	_, _, err = renderRow(m, values, kinds, false)
	require.ErrorContains(t, err, "array of objects")
}

func TestRowCatalogJSONSelection(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mysql    bool
		kind     string
		selected bool
		virtual  bool
		valid    bool
	}{
		{"postgres json", false, "json", true, false, true},
		{"postgres jsonb", false, "jsonb", true, false, true},
		{"mysql json", true, "json", true, false, true},
		{"raw JSON is not allowed", false, "json", false, false, false},
		{"raw MySQL JSON is not allowed", true, "json", false, false, false},
		{"virtual source cannot bypass selection", false, "jsonb", false, true, false},
		{"selection requires JSON", false, "text", true, false, false},
		{"binary remains unsupported", true, "blob", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewPostgresDatabaseConnector()
			idType := "int8"
			if tc.mysql {
				c, idType = NewMySQLDatabaseConnector(), "bigint"
			}
			tx, mock := rowMockTx(t)
			rows := sqlmock.NewRows([]string{"column", "type"}).AddRow("id", idType).AddRow("details", tc.kind)
			if tc.mysql {
				mock.ExpectQuery(regexp.QuoteMeta(mysqlColumns)).WithArgs("public", "public", "docs", "docs", "details", "id").WillReturnRows(rows)
			} else {
				mock.ExpectQuery("SELECT a.attname::text").WithArgs("public", "docs").WillReturnRows(rows)
			}
			if tc.valid {
				mock.ExpectQuery("SELECT MIN").WithArgs("public", "docs").
					WillReturnRows(sqlmock.NewRows([]string{"key", "count"}).AddRow("id", 1))
			}
			m := RowMapping{PrimaryKey: "id", BodyTemplate: "{{details}}"}
			if tc.selected {
				m.JSONKeys = map[string][]string{"details": {"name"}}
			}
			if tc.virtual {
				m.Fields = []VirtualField{{Name: "product", Column: "details", Key: "name", Type: ScalarText}}
			}
			_, err := c.inspectRowColumns(context.Background(), tx, table{Schema: "public", Name: "docs", Columns: []string{"id", "details"}}, m)
			if tc.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				if rowJsonType(tc.kind) && !tc.selected {
					require.ErrorContains(t, err, `JSON column "details" requires explicit json_keys path selection`)
				}
			}
			mock.ExpectRollback()
		})
	}
}

func TestDiscoveredColumnTypes(t *testing.T) {
	t.Run("postgres", func(t *testing.T) {
		tx, mock := rowMockTx(t)
		mock.ExpectQuery(regexp.QuoteMeta(postgresDiscoverTables)).WillReturnRows(
			sqlmock.NewRows([]string{"schema", "table", "column", "type"}).
				AddRow("public", "docs", "id", "int8").AddRow("public", "docs", "details", "jsonb"))
		rows, err := tx.QueryContext(context.Background(), postgresDiscoverTables)
		require.NoError(t, err)
		defer rows.Close()
		tables, err := scanTables(rows)
		require.NoError(t, err)
		require.Equal(t, map[string]string{"id": "int8", "details": "jsonb"}, tables[0].ColumnTypes)
		mock.ExpectRollback()
	})
	t.Run("mysql", func(t *testing.T) {
		tx, mock := rowMockTx(t)
		mock.ExpectQuery("SELECT TABLE_NAME, COLUMN_NAME, DATA_TYPE").WillReturnRows(
			sqlmock.NewRows([]string{"table", "column", "type"}).AddRow("docs", "id", "bigint").AddRow("docs", "details", "json"))
		tables, err := discoverMySQLTables(context.Background(), tx, "app")
		require.NoError(t, err)
		require.Equal(t, map[string]string{"id": "bigint", "details": "json"}, tables[0].ColumnTypes)
		mock.ExpectRollback()
	})
}

func TestRowJsonType(t *testing.T) {
	cases := map[string]bool{
		"json": true, "jsonb": true, "JSON": true, "JsonB": true,
		"text": false, "int8": false, "": false,
	}
	for in, want := range cases {
		if got := rowJsonType(in); got != want {
			t.Fatalf("rowJsonType(%q)=%v want %v", in, got, want)
		}
	}
}

func TestVirtualValueText(t *testing.T) {
	cases := []struct {
		name  string
		value any
		key   string
		want  string
	}{
		{"string", []byte(`{"status":"open"}`), "status", "open"},
		{"number", []byte(`{"pri":3}`), "pri", "3"},
		{"bool", []byte(`{"on":true}`), "on", "true"},
		{"missing key", []byte(`{"x":1}`), "missing", ""},
		{"nil value", nil, "k", ""},
		{"malformed json", []byte(`not json`), "k", ""},
		{"not an object", []byte(`[1,2]`), "k", ""},
		{"null field", []byte(`{"k":null}`), "k", ""},
		{"object value rendered compact", []byte(`{"o":{"a":1}}`), "o", `{"a":1}`},
		{"string source", `{"status":"open"}`, "status", "open"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := virtualValueText(c.value, c.key)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != c.want {
				t.Fatalf("got %q want %q", got, c.want)
			}
		})
	}
}

func TestRowMappingColumnsResolvesVirtualToSource(t *testing.T) {
	m := RowMapping{
		PrimaryKey:      "id",
		TitleTemplate:   "{{status}}",
		BodyTemplate:    "{{subject}}",
		SelectedColumns: []string{"subject"},
		Fields: []VirtualField{
			{Name: "status", Column: "meta", Key: "status", Type: ScalarText},
		},
	}
	cols, err := m.columns()
	if err != nil {
		t.Fatalf("columns: %v", err)
	}
	if !slices.Contains(cols, "meta") {
		t.Fatalf("expected source column meta in %v", cols)
	}
	if slices.Contains(cols, "status") {
		t.Fatalf("virtual name must not appear as a fetched column: %v", cols)
	}
	if !slices.Contains(cols, "id") || !slices.Contains(cols, "subject") {
		t.Fatalf("expected id and subject in %v", cols)
	}
}

func TestRenderRowExtractsVirtualFields(t *testing.T) {
	m := RowMapping{
		ResourceID:    "pgdb:public.issues",
		PrimaryKey:    "id",
		TitleTemplate: "Issue {{id}}: {{status}}",
		BodyTemplate:  "status={{status}} pri={{priority}}",
		Fields: []VirtualField{
			{Name: "status", Column: "meta", Key: "status", Type: ScalarText},
			{Name: "priority", Column: "meta", Key: "pri", Type: ScalarInt},
		},
	}
	values := map[string]any{
		"id":   int64(42),
		"meta": []byte(`{"status":"open","pri":3}`),
	}
	kinds := map[string]string{"id": "int8", "meta": "jsonb"}
	item, _, err := renderRow(m, values, kinds, false)
	if err != nil {
		t.Fatalf("renderRow: %v", err)
	}
	if item.Title != "Issue 42: open" {
		t.Fatalf("title got %q want %q", item.Title, "Issue 42: open")
	}
	body := string(item.Content)
	if !strings.Contains(body, "status=open") || !strings.Contains(body, "pri=3") {
		t.Fatalf("body missing virtual values: %q", body)
	}
}

func TestRenderRowVirtualMissingKeyRendersEmpty(t *testing.T) {
	m := RowMapping{
		ResourceID:    "pgdb:public.t",
		PrimaryKey:    "id",
		TitleTemplate: "[{{status}}]",
		BodyTemplate:  "{{id}}",
		Fields:        []VirtualField{{Name: "status", Column: "meta", Key: "status", Type: ScalarText}},
	}
	values := map[string]any{"id": int64(1), "meta": []byte(`{"other":1}`)}
	kinds := map[string]string{"id": "int8", "meta": "jsonb"}
	item, _, err := renderRow(m, values, kinds, false)
	if err != nil {
		t.Fatalf("renderRow: %v", err)
	}
	if item.Title != "[]" {
		t.Fatalf("missing key should render empty, got %q", item.Title)
	}
}
