package dbdictionary

import (
	"slices"
	"strings"
	"testing"
)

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
		PrimaryKey:    "id",
		TitleTemplate: "{{status}}",
		BodyTemplate:  "{{subject}}",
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
