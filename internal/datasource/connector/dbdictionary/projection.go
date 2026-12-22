package dbdictionary

import (
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

func validateJSONKeys(selections map[string][]string, descriptions map[string]map[string]string, columns []string) error {
	if len(selections) > 100 || len(descriptions) > 100 {
		return errors.New("too many JSON field selections")
	}
	for column, keys := range selections {
		if !slices.Contains(columns, column) || !identifier.MatchString(column) ||
			sensitiveColumn.MatchString(column) || len(keys) == 0 || len(keys) > 100 {
			return errors.New("JSON subfields require a mapped non-sensitive column and 1 to 100 keys")
		}
		if _, err := jsonSelectionTree(keys); err != nil {
			return err
		}
	}
	for column, meanings := range descriptions {
		if len(meanings) > 100 {
			return errors.New("too many JSON subfield descriptions")
		}
		for key, description := range meanings {
			if !slices.Contains(selections[column], key) || len(description) > 1024 || !utf8.ValidString(description) ||
				strings.Contains(description, "{{") || strings.Contains(description, "}}") {
				return errors.New("invalid JSON subfield description")
			}
		}
	}
	return nil
}

type jsonSelectionNode struct {
	leaf     bool
	children map[string]*jsonSelectionNode
}

// Pointer segments name object keys only. Arrays are traversed without flattening.
func jsonSelectionSegments(key string) ([]string, error) {
	invalid := errors.New("JSON subfield keys must be unique non-sensitive identifiers or valid JSON pointer paths")
	if key == "$" {
		return nil, nil
	}
	if !strings.HasPrefix(key, "/") {
		if !virtualKeyPattern.MatchString(key) || sensitiveColumn.MatchString(key) {
			return nil, invalid
		}
		return []string{key}, nil
	}
	if len(key) > 2048 || !utf8.ValidString(key) {
		return nil, invalid
	}
	parts := strings.Split(key[1:], "/")
	if len(parts) > 12 {
		return nil, invalid
	}
	for i, part := range parts {
		for p := 0; p < len(part); p++ {
			if part[p] == '~' {
				if p+1 == len(part) || (part[p+1] != '0' && part[p+1] != '1') {
					return nil, invalid
				}
				p++
			}
		}
		part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
		if len(part) > 256 || strings.ContainsAny(part, "\x00\r\n") || sensitiveColumn.MatchString(part) {
			return nil, invalid
		}
		parts[i] = part
	}
	return parts, nil
}

func jsonSelectionTree(keys []string) (*jsonSelectionNode, error) {
	root := &jsonSelectionNode{}
	if len(keys) == 0 || len(keys) > 100 {
		return nil, errors.New("JSON selections require 1 to 100 paths")
	}
	for _, key := range keys {
		parts, err := jsonSelectionSegments(key)
		if err != nil {
			return nil, err
		}
		node := root
		for _, part := range parts {
			if node.leaf {
				return nil, errors.New("JSON selection paths must not overlap")
			}
			if node.children == nil {
				node.children = map[string]*jsonSelectionNode{}
			}
			if node.children[part] == nil {
				node.children[part] = &jsonSelectionNode{}
			}
			node = node.children[part]
		}
		if node.leaf || len(node.children) > 0 {
			return nil, errors.New("JSON selection paths must be unique and must not overlap")
		}
		node.leaf = true
	}
	return root, nil
}

// Keep array entries and nesting intact. RawMessage preserves numeric precision.
func selectedJSONText(value any, keys []string) (string, error) {
	if value == nil {
		return "", nil
	}
	root, err := jsonSelectionTree(keys)
	if err != nil {
		return "", err
	}
	text, err := rowText(value)
	if err != nil {
		return "", err
	}
	raw := json.RawMessage(strings.TrimSpace(text))
	if !json.Valid(raw) {
		return "", errors.New("selected JSON field contains invalid JSON")
	}
	legacy := true
	for _, key := range keys {
		if key == "$" || strings.HasPrefix(key, "/") {
			legacy = false
		}
	}
	if legacy && raw[0] != '{' && raw[0] != '[' && string(raw) != "null" {
		return "", errors.New("selected JSON field requires an object or an array of objects")
	}
	remaining := 10000
	var project func(json.RawMessage, *jsonSelectionNode, int) (any, error)
	project = func(raw json.RawMessage, node *jsonSelectionNode, depth int) (any, error) {
		remaining--
		if !legacy && (depth > 32 || remaining < 0) {
			return nil, errors.New("selected JSON structure exceeds depth or node limits")
		}
		raw = json.RawMessage(strings.TrimSpace(string(raw)))
		if string(raw) == "null" {
			return raw, nil
		}
		switch raw[0] {
		case '[':
			if legacy && node.leaf {
				return nil, errors.New("selected JSON subfield must be scalar; use pointer paths for nested values")
			}
			var entries []json.RawMessage
			if err := json.Unmarshal(raw, &entries); err != nil {
				return nil, errors.New("could not read selected JSON array")
			}
			out := make([]any, 0, len(entries))
			for _, entry := range entries {
				if legacy && strings.TrimSpace(string(entry))[0] != '{' {
					return nil, errors.New("selected JSON field requires an object or an array of objects")
				}
				v, err := project(entry, node, depth+1)
				if err != nil {
					return nil, err
				}
				out = append(out, v)
			}
			return out, nil
		case '{':
			if node.leaf {
				return nil, errors.New("selected JSON structure changed: select explicit paths inside objects")
			}
			var object map[string]json.RawMessage
			if err := json.Unmarshal(raw, &object); err != nil {
				return nil, errors.New("could not read selected JSON object")
			}
			out := map[string]any{}
			for key, child := range node.children {
				if raw, exists := object[key]; exists {
					v, err := project(raw, child, depth+1)
					if err != nil {
						return nil, err
					}
					out[key] = v
				}
			}
			return out, nil
		default:
			if !node.leaf {
				return nil, errors.New("selected JSON structure changed: an object or array was expected")
			}
			return raw, nil
		}
	}
	selected, err := project(raw, root, 0)
	if err != nil {
		return "", err
	}
	result, err := json.Marshal(selected)
	if err != nil {
		return "", errors.New("could not render selected JSON paths")
	}
	return rowText(string(result))
}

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
// key: it cannot break out of the string-literal (PostgreSQL '->>”key”') or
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

// rowJsonType recognizes JSON/JSONB sources for configured sync/query projections.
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
