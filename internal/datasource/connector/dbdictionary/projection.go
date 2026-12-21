package dbdictionary

import (
	"encoding/json"
	"errors"
	"regexp"
	"strings"
)

// ScalarType is the normalized output type of a virtual field. The SQL
// generator and the read-only query path only ever see these scalar types;
// JSON path extraction casts to one of them so the LLM-facing schema is always
// scalar. See docs/design/database-knowledge-source-adaptation.md §4.
type ScalarType string

const (
	ScalarText      ScalarType = "text"
	ScalarInt       ScalarType = "int"
	ScalarFloat     ScalarType = "float"
	ScalarBool      ScalarType = "bool"
	ScalarTimestamp ScalarType = "timestamp"
	ScalarDate      ScalarType = "date"
	ScalarUUID      ScalarType = "uuid"
)

// virtualKeyPattern restricts a JSON object key used in a path expression to
// identifier-safe characters. This is the read-only safety boundary for the
// key: it cannot break out of the string-literal (PostgreSQL '->>''key''') or
// JSON-path (MySQL '$.key') context in the generated SQL. No quotes,
// backslashes, dots, or parentheses are allowed. Keys with other characters
// (spaces, hyphens, nested paths) are deferred to Phase 3.
var virtualKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,62}$`)

// VirtualField exposes one scalar value extracted from a JSON/JSONB column as
// a queryable virtual column. The SQL generator sees {Name, Type} as a regular
// scalar column; when the generated SQL references Name, the query rewriter
// (querySpec.resolve / querySpec.col) emits the physical path expression
// produced by virtualExpr instead of a bare column reference. This keeps JSON
// operators out of the LLM's SQL and confined to virtualExpr — the single
// point of control for read-only JSON safety.
type VirtualField struct {
	Name   string     `json:"name"`   // virtual column name, LLM-facing, identifier-safe, must not collide with physical columns
	Column string     `json:"column"` // physical JSON/JSONB column on the same table
	Key    string     `json:"key"`    // single-level JSON object key (identifier-safe in this phase)
	Type   ScalarType `json:"type"`   // normalized output type
}

// validateVirtualField performs syntactic validation of a virtual field
// definition. physical (when non-nil) is the set of physical column names on
// the table, used to confirm the source Column exists; JSON/JSONB type of that
// column is checked live in selectedQueryTables when the field is attached.
func validateVirtualField(f VirtualField, physical map[string]bool) error {
	if !identifier.MatchString(f.Name) || sensitiveColumn.MatchString(f.Name) {
		return errors.New("virtual field name must be a non-sensitive identifier")
	}
	if !identifier.MatchString(f.Column) || sensitiveColumn.MatchString(f.Column) {
		return errors.New("virtual field source column must be a non-sensitive identifier")
	}
	if !virtualKeyPattern.MatchString(f.Key) {
		return errors.New("virtual field key must be identifier-safe")
	}
	switch f.Type {
	case ScalarText, ScalarInt, ScalarFloat, ScalarBool, ScalarTimestamp, ScalarDate, ScalarUUID:
	default:
		return errors.New("virtual field type is unsupported")
	}
	if physical != nil && !physical[f.Column] {
		return errors.New("virtual field source column does not exist on the table")
	}
	return nil
}

// rowJsonType reports whether a catalog type is JSON/JSONB. The sync path
// (inspectRowColumns) uses it to admit a non-scalar column only when it is the
// configured source of a virtual field.
func rowJsonType(kind string) bool {
	switch strings.ToLower(kind) {
	case "json", "jsonb":
		return true
	}
	return false
}

// virtualValueText extracts a single-level key from a JSON/JSONB column value
// (scanned as []byte or string) and renders it as text for the synced document.
// Used by the sync render path (renderRow) to resolve {{virtual_name}}
// placeholders. Robust by design: nil, missing key, non-object document, or
// malformed JSON all yield ("", nil) so one bad row never aborts the sync.
func virtualValueText(value any, key string) (string, error) {
	if value == nil {
		return "", nil
	}
	var data []byte
	switch v := value.(type) {
	case []byte:
		data = v
	case string:
		data = []byte(v)
	default:
		return rowText(value)
	}
	var doc any
	if err := json.Unmarshal(data, &doc); err != nil {
		return "", nil
	}
	obj, ok := doc.(map[string]any)
	if !ok {
		return "", nil
	}
	v, ok := obj[key]
	if !ok || v == nil {
		return "", nil
	}
	if text, err := rowText(v); err == nil {
		return text, nil
	}
	// Non-scalar JSON value (object/array): render compact JSON so the document
	// shows something rather than failing the row.
	compact, err := json.Marshal(v)
	if err != nil {
		return "", nil
	}
	return string(compact), nil
}

// findVirtualField returns the virtual field with the given name on the table,
// or nil if the name is not a configured virtual column. Used by resolve to
// recognize virtual column references in the parsed SQL.
func findVirtualField(t table, name string) *VirtualField {
	for i := range t.VirtualFields {
		if t.VirtualFields[i].Name == name {
			return &t.VirtualFields[i]
		}
	}
	return nil
}

// validateVirtualFields validates a list and checks that virtual names do not
// collide with each other or with physical column names.
func validateVirtualFields(fields []VirtualField, physical map[string]bool) error {
	seen := make(map[string]bool, len(fields))
	for _, f := range fields {
		if err := validateVirtualField(f, physical); err != nil {
			return err
		}
		if seen[f.Name] {
			return errors.New("duplicate virtual field name")
		}
		if physical != nil && physical[f.Name] {
			return errors.New("virtual field name collides with a physical column")
		}
		seen[f.Name] = true
	}
	return nil
}

// virtualExpr returns the physical SQL expression for a virtual field
// reference, qualified by the table alias. It is the ONLY place JSON operators
// are produced, so it is the single point of control for read-only JSON
// safety. The generated forms (always self-parenthesized for safe embedding in
// any SELECT/WHERE/ORDER BY position):
//
//	PostgreSQL:
//	  (alias."col"->>'key')                  text / uuid-as-text
//	  (alias."col"->>'key')::int             int
//	  (alias."col"->>'key')::numeric         float
//	  (alias."col"->>'key')::boolean         bool
//	  (alias."col"->>'key')::timestamptz     timestamp
//	  (alias."col"->>'key')::date            date
//	  (alias."col"->>'key')::uuid            uuid
//	MySQL:
//	  JSON_UNQUOTE(JSON_EXTRACT(alias.`col`, '$.key'))            text / uuid-as-text
//	  CAST(JSON_EXTRACT(alias.`col`, '$.key') AS SIGNED)          int / bool (0/1)
//	  CAST(JSON_EXTRACT(alias.`col`, '$.key') AS DECIMAL(65,10))  float
//	  CAST(JSON_EXTRACT(alias.`col`, '$.key') AS DATETIME)        timestamp
//	  CAST(JSON_EXTRACT(alias.`col`, '$.key') AS DATE)            date
//
// Key and Column are identifier-validated before this function is reached, so
// no quoting/escaping of those fragments is needed beyond the standard
// identifier quoting applied by s.ident.
func (s *querySpec) virtualExpr(alias string, vf VirtualField) string {
	col := s.ident(alias) + "." + s.ident(vf.Column)
	if s.mysql {
		extracted := "JSON_EXTRACT(" + col + ", '$." + vf.Key + "')"
		switch vf.Type {
		case ScalarText, ScalarUUID:
			return "JSON_UNQUOTE(" + extracted + ")"
		case ScalarInt, ScalarBool:
			return "CAST(" + extracted + " AS SIGNED)"
		case ScalarFloat:
			return "CAST(" + extracted + " AS DECIMAL(65,10))"
		case ScalarTimestamp:
			return "CAST(" + extracted + " AS DATETIME)"
		case ScalarDate:
			return "CAST(" + extracted + " AS DATE)"
		}
		return "JSON_UNQUOTE(" + extracted + ")"
	}
	extracted := col + "->>'" + vf.Key + "'"
	switch vf.Type {
	case ScalarText:
		return "(" + extracted + ")"
	case ScalarInt:
		return "(" + extracted + ")::int"
	case ScalarFloat:
		return "(" + extracted + ")::numeric"
	case ScalarBool:
		return "(" + extracted + ")::boolean"
	case ScalarTimestamp:
		return "(" + extracted + ")::timestamptz"
	case ScalarDate:
		return "(" + extracted + ")::date"
	case ScalarUUID:
		return "(" + extracted + ")::uuid"
	}
	return "(" + extracted + ")"
}
