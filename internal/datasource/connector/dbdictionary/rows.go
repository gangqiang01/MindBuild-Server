package dbdictionary

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/types"
)

const rowStateLimit = 10000
const rowPendingLimit = 2 * rowStateLimit
const rowValueLimit = 256 << 10
const rowDocumentLimit = 1 << 20
const rowPreviewLimit = 20

// RowMapping deliberately has no SQL expressions, joins, or attachment settings.
type RowMapping struct {
	ResourceID          string                       `json:"resource_id"`
	PrimaryKey          string                       `json:"primary_key"`
	UpdatedAt           string                       `json:"updated_at,omitempty"`
	DeletedColumn       string                       `json:"deleted_column,omitempty"`
	TitleTemplate       string                       `json:"title_template"`
	BodyTemplate        string                       `json:"body_template"`
	MetadataColumns     []string                     `json:"metadata_columns,omitempty"`
	SelectedColumns     []string                     `json:"selected_columns,omitempty"`
	ColumnDescriptions  map[string]string            `json:"column_descriptions,omitempty"`
	ColumnEnums         map[string][]ColumnEnum      `json:"column_enums,omitempty"`
	Fields              []VirtualField               `json:"fields,omitempty"`
	JSONKeys            map[string][]string          `json:"json_keys,omitempty"`
	JSONKeyDescriptions map[string]map[string]string `json:"json_key_descriptions,omitempty"`
}

type ColumnEnum struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

type QueryMapping struct {
	ResourceID          string                       `json:"resource_id"`
	Description         string                       `json:"description,omitempty"`
	ColumnDescriptions  map[string]string            `json:"column_descriptions,omitempty"`
	ColumnEnums         map[string][]ColumnEnum      `json:"column_enums,omitempty"`
	Fields              []VirtualField               `json:"fields,omitempty"`
	JSONKeys            map[string][]string          `json:"json_keys,omitempty"`
	JSONKeyDescriptions map[string]map[string]string `json:"json_key_descriptions,omitempty"`
}

// RowSettings bounds an entire sync, not just a page. Hashes and identities live
// in the persisted cursor, so datasets above 10,000 rows require a repository-
// backed identity store rather than increasing this limit.
type RowSettings struct {
	Mappings          []RowMapping   `json:"mappings"`
	PageSize          int            `json:"page_size,omitempty"`
	MaxRows           int            `json:"max_rows,omitempty"`
	ReconcileInterval int            `json:"reconcile_interval,omitempty"`
	QueryEnabled      *bool          `json:"query_enabled,omitempty"`
	SyncEnabled       *bool          `json:"sync_enabled,omitempty"`
	QueryResourceIDs  []string       `json:"query_resource_ids,omitempty"`
	SyncResourceIDs   []string       `json:"sync_resource_ids,omitempty"`
	QueryMappings     []QueryMapping `json:"query_mappings,omitempty"`
	Relationships     []relationship `json:"relationships,omitempty"`
}

var rowPlaceholder = regexp.MustCompile(`\{\{\s*\.?([A-Za-z_][A-Za-z0-9_]{0,62})\s*\}\}`)
var ErrCapabilityDisabled = errors.New("database capability is disabled")

func parseRowSettings(cfg *types.DataSourceConfig) (RowSettings, error) {
	s := RowSettings{PageSize: 100, MaxRows: rowStateLimit, ReconcileInterval: 86400}
	if cfg == nil {
		return s, errors.New("database row settings are required")
	}
	raw, err := json.Marshal(cfg.Settings)
	if err != nil {
		return s, errors.New("invalid database row settings")
	}
	if string(raw) == "null" {
		raw = []byte("{}")
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil || s.PageSize < 1 || s.PageSize > 100 ||
		s.MaxRows < 1 || s.MaxRows > rowStateLimit || s.ReconcileInterval < 60 || s.ReconcileInterval > 2592000 ||
		len(s.Mappings) > 100 {
		return s, errors.New("invalid database row settings or bounds")
	}
	if s.QueryEnabled != nil && !*s.QueryEnabled && s.SyncEnabled != nil && !*s.SyncEnabled {
		return s, errors.New("at least one database capability must be enabled")
	}
	if err := validateQueryMappings(s.QueryMappings); err != nil {
		return s, err
	}
	if err := validateRelationships(s.Relationships); err != nil {
		return s, err
	}
	return s, nil
}

// validateRelationships checks the administrator-configured table relationships
// used to gate multi-table JOINs in the Text-to-SQL path. Endpoints must be
// identifier-safe and non-sensitive; live column/table existence is enforced by
// the query parser at bind/resolve time, so a misconfigured reference surfaces
// as a read-only query error, never an injection.
func validateRelationships(rels []relationship) error {
	if len(rels) > 100 {
		return errors.New("too many database relationships")
	}
	seen := map[string]bool{}
	for _, r := range rels {
		if len(r.Description) > 1024 || !utf8.ValidString(r.Description) ||
			strings.Contains(r.Description, "{{") || strings.Contains(r.Description, "}}") {
			return errors.New("invalid database relationship description")
		}
		if !identifier.MatchString(r.From.Schema) || !identifier.MatchString(r.From.Table) ||
			!identifier.MatchString(r.From.Column) || sensitiveColumn.MatchString(r.From.Column) ||
			!identifier.MatchString(r.To.Schema) || !identifier.MatchString(r.To.Table) ||
			!identifier.MatchString(r.To.Column) || sensitiveColumn.MatchString(r.To.Column) {
			return errors.New("relationship endpoints must be non-sensitive identifiers")
		}
		if r.From == r.To {
			return errors.New("relationship must link two distinct columns")
		}
		key := r.From.label() + "|" + r.To.label()
		reverse := r.To.label() + "|" + r.From.label()
		if seen[key] || seen[reverse] {
			return errors.New("duplicate relationship")
		}
		seen[key] = true
	}
	return nil
}

func validateQueryMappings(mappings []QueryMapping) error {
	if len(mappings) > 100 {
		return errors.New("too many database query mappings")
	}
	seen := map[string]bool{}
	for _, mapping := range mappings {
		if mapping.ResourceID == "" || seen[mapping.ResourceID] ||
			len(mapping.Description) > 1024 || !utf8.ValidString(mapping.Description) ||
			strings.Contains(mapping.Description, "{{") || strings.Contains(mapping.Description, "}}") ||
			len(mapping.ColumnDescriptions) > maxDiscoveredColumns {
			return errors.New("invalid database query table description")
		}
		seen[mapping.ResourceID] = true
		if err := validateVirtualFields(mapping.Fields, nil); err != nil {
			return err
		}
		selected := map[string]bool{}
		for name, description := range mapping.ColumnDescriptions {
			if len(description) > 1024 || !utf8.ValidString(description) ||
				strings.Contains(description, "{{") || strings.Contains(description, "}}") {
				return errors.New("invalid database query column description")
			}
			selected[name] = true
		}
		for name := range mapping.ColumnEnums {
			selected[name] = true
		}
		var jsonColumns []string
		for name := range mapping.JSONKeys {
			jsonColumns = append(jsonColumns, name)
		}
		if err := validateJSONKeys(mapping.JSONKeys, mapping.JSONKeyDescriptions, jsonColumns); err != nil {
			return err
		}
		for name := range selected {
			if !identifier.MatchString(name) || sensitiveColumn.MatchString(name) {
				return errors.New("query descriptions must reference non-sensitive identifier columns")
			}
		}
		if err := validateColumnEnums(RowMapping{ColumnEnums: mapping.ColumnEnums}, selected); err != nil {
			return err
		}
	}
	return nil
}

// DatabaseScope preserves the legacy shared table selection when a scope is
// absent. Explicit empty scopes remain empty and never grant additional access.
func DatabaseScope(cfg *types.DataSourceConfig, query bool) ([]string, error) {
	if cfg == nil {
		return nil, errors.New("database source configuration is required")
	}
	if types.IsDatabaseDictionary(cfg.Type) {
		return cfg.ResourceIDs, nil
	}
	settings, err := parseRowSettings(cfg)
	if err != nil {
		return nil, err
	}
	enabled, scope := settings.SyncEnabled, settings.SyncResourceIDs
	scopeKey := "sync_resource_ids"
	if query {
		enabled, scope = settings.QueryEnabled, settings.QueryResourceIDs
		scopeKey = "query_resource_ids"
	}
	if enabled != nil && !*enabled {
		return nil, ErrCapabilityDisabled
	}
	if scope == nil {
		if _, present := cfg.Settings[scopeKey]; present {
			return nil, errors.New("database capability scope must be an array")
		}
		scope = cfg.ResourceIDs
	}
	available := make(map[string]bool, len(cfg.ResourceIDs))
	for _, id := range cfg.ResourceIDs {
		available[id] = true
	}
	seen := make(map[string]bool, len(scope))
	for _, id := range scope {
		if !available[id] || seen[id] {
			return nil, errors.New("database capability scope contains an invalid table")
		}
		seen[id] = true
	}
	return scope, nil
}

func rowTemplateColumns(text string) ([]string, error) {
	if len(text) > 16384 {
		return nil, errors.New("database row template is too large")
	}
	remaining := rowPlaceholder.ReplaceAllString(text, "")
	if strings.Contains(remaining, "{{") || strings.Contains(remaining, "}}") {
		return nil, errors.New("templates support only approved column placeholders")
	}
	var names []string
	for _, match := range rowPlaceholder.FindAllStringSubmatch(text, -1) {
		names = append(names, match[1])
	}
	return names, nil
}

func (m RowMapping) columns() ([]string, error) {
	virtual := map[string]VirtualField{}
	for _, vf := range m.Fields {
		virtual[vf.Name] = vf
	}
	names := []string{m.PrimaryKey}
	for _, name := range []string{m.UpdatedAt, m.DeletedColumn} {
		if name != "" {
			names = append(names, name)
		}
	}
	for _, text := range []string{m.TitleTemplate, m.BodyTemplate} {
		refs, err := rowTemplateColumns(text)
		if err != nil {
			return nil, err
		}
		for _, name := range refs {
			// A template placeholder that names a virtual field resolves to its
			// physical JSON source column (fetched so its value can be extracted
			// at render time); other placeholders are physical columns.
			if vf, ok := virtual[name]; ok {
				names = append(names, vf.Column)
			} else {
				names = append(names, name)
			}
		}
	}
	names = append(names, m.MetadataColumns...)
	names = append(names, m.SelectedColumns...)
	slices.Sort(names)
	return slices.Compact(names), nil
}

// validateRowMappings performs the structural, database-independent checks
// on row mappings: unique well-formed resources, required templates, and
// identifier/sensitive-name rules. Column existence, types and primary-key
// correctness are verified live by inspectRowColumns after introspection.
func validateRowMappings(prefix string, s RowSettings) error {
	seen := map[string]bool{}
	for _, m := range s.Mappings {
		if !strings.HasPrefix(m.ResourceID, prefix) || seen[m.ResourceID] || m.PrimaryKey == "" ||
			strings.TrimSpace(m.TitleTemplate) == "" || strings.TrimSpace(m.BodyTemplate) == "" ||
			len(m.MetadataColumns) > 100 || len(m.SelectedColumns) > 100 {
			return errors.New("row mapping requires a unique table resource, primary key, title and body")
		}
		seen[m.ResourceID] = true
		selected := make(map[string]bool, len(m.SelectedColumns))
		for _, name := range m.SelectedColumns {
			if selected[name] {
				return errors.New("duplicate selected database column")
			}
			selected[name] = true
		}
		if err := validateVirtualFields(m.Fields, nil); err != nil {
			return err
		}
		for _, vf := range m.Fields {
			if selected[vf.Name] {
				return errors.New("virtual field name collides with a selected column")
			}
		}
		for name, description := range m.ColumnDescriptions {
			if !selected[name] || len(description) > 1024 || !utf8.ValidString(description) ||
				strings.Contains(description, "{{") || strings.Contains(description, "}}") {
				return errors.New("invalid database column description")
			}
		}
		if err := validateColumnEnums(m, selected); err != nil {
			return err
		}
		columns, err := m.columns()
		if err != nil {
			return err
		}
		if err := validateJSONKeys(m.JSONKeys, m.JSONKeyDescriptions, columns); err != nil {
			return err
		}
		for _, name := range columns {
			if !identifier.MatchString(name) || sensitiveColumn.MatchString(name) {
				return errors.New("row mappings must reference only non-sensitive identifier columns, including keys")
			}
		}
	}
	return nil
}

func validateColumnEnums(m RowMapping, selected map[string]bool) error {
	if len(m.ColumnEnums) > 100 {
		return errors.New("too many database enum fields")
	}
	for name, entries := range m.ColumnEnums {
		if !selected[name] || !identifier.MatchString(name) || sensitiveColumn.MatchString(name) || len(entries) > 100 {
			return errors.New("invalid database enum field")
		}
		seen := map[string]bool{}
		for _, entry := range entries {
			if strings.TrimSpace(entry.Value) == "" || strings.TrimSpace(entry.Label) == "" ||
				len(entry.Value) > 256 || len(entry.Label) > 1024 ||
				!utf8.ValidString(entry.Value) || !utf8.ValidString(entry.Label) || seen[entry.Value] {
				return errors.New("invalid or duplicate database enum value")
			}
			seen[entry.Value] = true
		}
	}
	return nil
}

type rowRecord struct {
	Resource string `json:"resource"`
	Hash     string `json:"hash"`
}

type rowSyncState struct {
	Version    int                  `json:"version"`
	ConfigHash string               `json:"config_hash"`
	Reconciled time.Time            `json:"reconciled"`
	Watermarks map[string]time.Time `json:"watermarks"`
	Records    map[string]rowRecord `json:"records"`
}

func rowState(cursor *types.SyncCursor) (rowSyncState, error) {
	s := rowSyncState{Version: 1, Watermarks: map[string]time.Time{}, Records: map[string]rowRecord{}}
	if cursor == nil || cursor.ConnectorCursor["rows"] == nil {
		return s, nil
	}
	raw, err := json.Marshal(cursor.ConnectorCursor["rows"])
	if err != nil || len(raw) > 16<<20 {
		return s, errors.New("invalid or oversized database row cursor")
	}
	if err := json.Unmarshal(raw, &s); err != nil || s.Version != 1 || len(s.Records) > rowPendingLimit ||
		len(s.Watermarks) > 100 || s.Records == nil || s.Watermarks == nil {
		return s, errors.New("invalid database row cursor")
	}
	return s, nil
}

func rowCursor(s rowSyncState, now time.Time) *types.SyncCursor {
	return &types.SyncCursor{LastSyncTime: now, ConnectorCursor: map[string]any{"rows": s}}
}

func rowKey(value any) (string, any, error) {
	switch v := value.(type) {
	case int64:
		return strconv.FormatInt(v, 10), v, nil
	case uint64:
		return strconv.FormatUint(v, 10), strconv.FormatUint(v, 10), nil
	case string:
		if v != "" && len(v) <= 512 && utf8.ValidString(v) {
			return v, v, nil
		}
	case []byte:
		return rowKey(string(v))
	}
	return "", nil, errors.New("row primary key must be a non-null integer, UUID or bounded string")
}

func rowText(value any) (string, error) {
	var text string
	switch v := value.(type) {
	case nil:
		return "", nil
	case string:
		text = v
	case []byte:
		text = string(v)
	case time.Time:
		text = v.UTC().Format(time.RFC3339Nano)
	case bool:
		text = strconv.FormatBool(v)
	case int64:
		text = strconv.FormatInt(v, 10)
	case uint64:
		text = strconv.FormatUint(v, 10)
	case float64:
		text = strconv.FormatFloat(v, 'g', -1, 64)
	default:
		return "", errors.New("unsupported row value")
	}
	if len(text) > rowValueLimit || !utf8.ValidString(text) {
		return "", errors.New("row value exceeds text bounds or is not UTF-8")
	}
	return text, nil
}

func rowColumnText(value any, kind string, mysql bool) (string, error) {
	if value == nil {
		return "", nil
	}
	kind = strings.ToLower(kind)
	if stamp, ok := value.(time.Time); ok {
		if mysql && stamp.IsZero() && (kind == "date" || kind == "datetime" || kind == "timestamp") {
			return "", errors.New("MySQL zero date or timestamp cannot be rendered")
		}
		switch kind {
		case "date":
			return stamp.Format("2006-01-02"), nil
		case "timestamp", "datetime":
			if mysql && kind == "timestamp" {
				return stamp.UTC().Format(time.RFC3339Nano), nil
			}
			return stamp.Format("2006-01-02T15:04:05.999999999"), nil
		case "timestamptz":
			return stamp.UTC().Format(time.RFC3339Nano), nil
		case "time":
			return stamp.Format("15:04:05.999999999"), nil
		}
	}
	return rowText(value)
}

func rowTime(value any) (time.Time, error) {
	if t, ok := value.(time.Time); ok && !t.IsZero() {
		return t.UTC(), nil
	}
	text, err := rowText(value)
	if err == nil {
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05.999999999"} {
			if t, err := time.Parse(layout, text); err == nil && !t.IsZero() {
				return t.UTC(), nil
			}
		}
	}
	return time.Time{}, errors.New("updated_at must contain a non-null timestamp")
}

func rowDeleted(value any) (bool, error) {
	switch v := value.(type) {
	case nil:
		return false, nil
	case bool:
		return v, nil
	case int64:
		if v == 0 || v == 1 {
			return v == 1, nil
		}
	case time.Time:
		return !v.IsZero(), nil
	case []byte:
		return rowDeleted(string(v))
	case string:
		switch strings.ToLower(v) {
		case "", "0", "false":
			return false, nil
		case "1", "true":
			return true, nil
		}
		if _, err := rowTime(v); err == nil {
			return true, nil
		}
	}
	return false, errors.New("deleted_column must be a boolean, 0/1 or nullable timestamp")
}

func renderRow(m RowMapping, values map[string]any, kinds map[string]string, mysql bool) (types.FetchedItem, string, error) {
	total := 0
	for name, value := range values {
		text, err := rowColumnText(value, kinds[name], mysql)
		if err != nil {
			return types.FetchedItem{}, "", err
		}
		total += len(text)
		if total > rowDocumentLimit {
			return types.FetchedItem{}, "", errors.New("row exceeds aggregate text limit")
		}
	}
	key, _, err := rowKey(values[m.PrimaryKey])
	if err != nil {
		return types.FetchedItem{}, "", err
	}
	item := types.FetchedItem{
		ExternalID:       m.ResourceID + ":row:" + hex.EncodeToString(sha256Sum([]byte(key))),
		SourceResourceID: m.ResourceID, ContentType: "text/markdown", Metadata: map[string]string{},
	}
	if m.UpdatedAt != "" {
		item.UpdatedAt, err = rowTime(values[m.UpdatedAt])
		if err != nil {
			return item, "", err
		}
	}
	if m.DeletedColumn != "" {
		item.IsDeleted, err = rowDeleted(values[m.DeletedColumn])
		if err != nil {
			return item, "", err
		}
	}
	virtualByName := map[string]VirtualField{}
	for _, vf := range m.Fields {
		virtualByName[vf.Name] = vf
	}
	columnText := func(name string) (string, error) {
		if keys := m.JSONKeys[name]; len(keys) > 0 {
			text, err := selectedJSONText(values[name], keys)
			if err != nil || text == "" || len(m.JSONKeyDescriptions[name]) == 0 {
				return text, err
			}
			descriptions, err := json.Marshal(m.JSONKeyDescriptions[name])
			if err != nil {
				return "", fmt.Errorf("render JSON subfield meanings: %w", err)
			}
			return rowText("JSON subfield meanings: " + string(descriptions) + "\n" + text)
		}
		return rowColumnText(values[name], kinds[name], mysql)
	}
	render := func(template string, explainEnums bool) (string, error) {
		var out strings.Builder
		position := 0
		for _, match := range rowPlaceholder.FindAllStringSubmatchIndex(template, -1) {
			name := template[match[2]:match[3]]
			var text string
			var err error
			if vf, isVirtual := virtualByName[name]; isVirtual && kinds[name] == "" {
				// Virtual field placeholder with no physical column of that name:
				// extract the value from the configured JSON source column.
				text, err = virtualValueText(values[vf.Column], vf.Key)
				if err != nil {
					return "", err
				}
			} else {
				text, err = columnText(name)
				if err != nil {
					return "", err
				}
				if explainEnums && values[name] != nil {
					for _, entry := range m.ColumnEnums[name] {
						if entry.Value == text {
							text += " (" + entry.Label + ")"
							break
						}
					}
				}
			}
			literal := template[position:match[0]]
			if out.Len()+len(literal)+len(text) > rowDocumentLimit {
				return "", errors.New("rendered row exceeds document limit")
			}
			out.WriteString(literal)
			out.WriteString(text)
			position = match[1]
		}
		if out.Len()+len(template)-position > rowDocumentLimit {
			return "", errors.New("rendered row exceeds document limit")
		}
		out.WriteString(template[position:])
		return out.String(), nil
	}
	item.Title, err = render(m.TitleTemplate, false)
	if err != nil || len(item.Title) > 4096 {
		return item, "", errors.New("row title is invalid or too large")
	}
	body, err := render(m.BodyTemplate, true)
	if err != nil {
		return item, "", err
	}
	item.Content = []byte(body)
	item.FileName = hex.EncodeToString(sha256Sum([]byte(item.ExternalID))) + ".md"
	for _, name := range m.MetadataColumns {
		text, err := columnText(name)
		if err != nil {
			return item, "", err
		}
		item.Metadata[name] = text
	}
	// UpdatedAt is a scan watermark, not content: timestamp-only changes are skipped.
	raw, _ := json.Marshal(struct {
		Title    string
		Body     string
		Metadata map[string]string
		Deleted  bool
	}{item.Title, body, item.Metadata, item.IsDeleted})
	return item, hex.EncodeToString(sha256Sum(raw)), nil
}

func sha256Sum(raw []byte) []byte {
	sum := sha256.Sum256(raw)
	return sum[:]
}

func rowScalarType(kind string) bool {
	switch strings.ToLower(kind) {
	case "int2", "int4", "int8", "smallint", "integer", "bigint", "tinyint", "mediumint", "int",
		"text", "varchar", "bpchar", "char", "character varying", "character", "uuid",
		"bool", "boolean", "numeric", "decimal", "float4", "float8", "float", "double", "double precision", "real",
		"date", "timestamp", "timestamptz", "datetime", "time":
		return true
	}
	return false
}

func rowPKType(kind string) bool {
	switch strings.ToLower(kind) {
	case "int2", "int4", "int8", "smallint", "integer", "bigint", "tinyint", "mediumint", "int",
		"text", "varchar", "bpchar", "char", "character varying", "character", "uuid":
		return true
	}
	return false
}

func rowTimestampType(kind string) bool {
	return slices.Contains([]string{"timestamp", "timestamptz", "datetime"}, strings.ToLower(kind))
}

// Inspect only catalog metadata before issuing any business-value SELECT.
func (c *Connector) inspectRowColumns(ctx context.Context, tx *sql.Tx, t table, m RowMapping) (map[string]string, error) {
	selected, err := m.columns()
	if err != nil {
		return nil, err
	}
	t.Columns = selected
	var columns []column
	if c.isMySQL() {
		columns, err = loadMySQLColumns(ctx, tx, t)
	} else {
		const query = `SELECT a.attname::text, CASE WHEN nt.nspname = 'pg_catalog' THEN ty.typname::text ELSE 'custom' END
FROM pg_catalog.pg_namespace n JOIN pg_catalog.pg_class c ON c.relnamespace=n.oid
JOIN pg_catalog.pg_attribute a ON a.attrelid=c.oid
JOIN pg_catalog.pg_type ty ON ty.oid=a.atttypid JOIN pg_catalog.pg_namespace nt ON nt.oid=ty.typnamespace
WHERE n.nspname=$1 AND c.relname=$2 AND c.relkind IN ('r','p')
AND a.attnum>0 AND NOT a.attisdropped AND has_column_privilege(c.oid,a.attnum,'SELECT')`
		var rows *sql.Rows
		rows, err = tx.QueryContext(ctx, query, t.Schema, t.Name)
		if err == nil {
			defer rows.Close()
			for rows.Next() {
				var col column
				if err = rows.Scan(&col.Name, &col.Type); err != nil {
					break
				}
				columns = append(columns, col)
				if len(columns) > 1600 {
					err = errors.New("catalog column limit exceeded")
					break
				}
			}
			if err == nil {
				err = rows.Err()
			}
			_ = rows.Close()
		}
	}
	if err != nil {
		return nil, errors.New("could not inspect database row column types")
	}
	kinds := map[string]string{}
	for _, col := range columns {
		kinds[col.Name] = col.Type
	}
	virtualSources := make(map[string]bool, len(m.Fields))
	for _, vf := range m.Fields {
		virtualSources[vf.Column] = true
	}
	directColumns := map[string]bool{m.PrimaryKey: true, m.UpdatedAt: true, m.DeletedColumn: true}
	for _, name := range append(slices.Clone(m.MetadataColumns), m.SelectedColumns...) {
		directColumns[name] = true
	}
	for _, template := range []string{m.TitleTemplate, m.BodyTemplate} {
		for _, match := range rowPlaceholder.FindAllStringSubmatch(template, -1) {
			directColumns[match[1]] = true
		}
	}
	for _, name := range t.Columns {
		kind, exists := kinds[name]
		if !exists {
			return nil, fmt.Errorf("row mapping column %q is missing or not readable", name)
		}
		if sensitiveColumn.MatchString(name) {
			return nil, fmt.Errorf("row mapping column %q is sensitive", name)
		}
		if len(m.JSONKeys[name]) > 0 {
			if !rowJsonType(kind) {
				return nil, fmt.Errorf("JSON subfield selection column %q must have JSON/JSONB type", name)
			}
			continue
		}
		if rowScalarType(kind) {
			continue
		}
		// Virtual fields still read their JSON source without exposing it.
		if virtualSources[name] && rowJsonType(kind) && !directColumns[name] {
			continue
		}
		if rowJsonType(kind) {
			return nil, fmt.Errorf("row mapping JSON column %q requires explicit json_keys path selection; configure allowed JSON paths in the sync field editor", name)
		}
		return nil, fmt.Errorf("row mapping column %q has unsupported type %q", name, kind)
	}
	if !rowPKType(kinds[m.PrimaryKey]) || m.UpdatedAt != "" && !rowTimestampType(kinds[m.UpdatedAt]) {
		return nil, errors.New("row mapping requires a scalar key and timestamp updated_at")
	}
	var pkName string
	var pkCount int
	if c.isMySQL() {
		err = tx.QueryRowContext(ctx, `SELECT MIN(COLUMN_NAME), COUNT(*) FROM information_schema.KEY_COLUMN_USAGE
WHERE BINARY TABLE_SCHEMA=BINARY ? AND BINARY TABLE_NAME=BINARY ? AND CONSTRAINT_NAME='PRIMARY'`,
			t.Schema, t.Name).Scan(&pkName, &pkCount)
	} else {
		err = tx.QueryRowContext(ctx, `SELECT MIN(a.attname::text), COUNT(*)
FROM pg_catalog.pg_index i JOIN pg_catalog.pg_class c ON c.oid=i.indrelid
JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
JOIN pg_catalog.pg_attribute a ON a.attrelid=c.oid AND a.attnum=ANY(i.indkey)
WHERE n.nspname=$1 AND c.relname=$2 AND i.indisprimary AND a.attnum>0`,
			t.Schema, t.Name).Scan(&pkName, &pkCount)
	}
	if err != nil || pkCount != 1 || pkName != m.PrimaryKey {
		return nil, errors.New("row mapping must use the table's single-column primary key")
	}
	return kinds, nil
}

type rowPosition struct {
	Key       any
	Timestamp time.Time
}

func (c *Connector) rowQuery(t table, m RowMapping, lower time.Time, after rowPosition, limit int) (string, []any) {
	quote := func(s string) string { return `"` + s + `"` }
	if c.isMySQL() {
		quote = func(s string) string { return "`" + s + "`" }
	}
	var args []any
	bind := func(v any) string {
		args = append(args, v)
		if c.isMySQL() {
			return "?"
		}
		return fmt.Sprintf("$%d", len(args))
	}
	var names []string
	for _, name := range t.Columns {
		names = append(names, quote(name))
	}
	query := "SELECT " + strings.Join(names, ", ") + " FROM " + quote(t.Schema) + "." + quote(t.Name)
	var where []string
	pk := quote(m.PrimaryKey)
	if !lower.IsZero() {
		stamp := quote(m.UpdatedAt)
		where = append(where, stamp+">="+bind(lower))
		if after.Key != nil {
			where = append(where, "("+stamp+">"+bind(after.Timestamp)+" OR ("+stamp+"="+bind(after.Timestamp)+" AND "+pk+">"+bind(after.Key)+"))")
		}
	} else if after.Key != nil {
		where = append(where, pk+">"+bind(after.Key))
	}
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY "
	if !lower.IsZero() {
		query += quote(m.UpdatedAt) + ", "
	}
	if limit < 1 || limit > 100 {
		limit = 100
	}
	query += pk + " LIMIT " + strconv.Itoa(limit)
	return query, args
}

func (c *Connector) fetchRows(ctx context.Context, cfg *types.DataSourceConfig, cursor *types.SyncCursor, full bool) ([]types.FetchedItem, *types.SyncCursor, error) {
	var items []types.FetchedItem
	bytes := 0
	next, err := c.walkRows(ctx, cfg, cursor, full, 0, func(item types.FetchedItem) error {
		bytes += len(item.Content) + len(item.Title)
		for key, value := range item.Metadata {
			bytes += len(key) + len(value)
		}
		if bytes > 32<<20 {
			return errors.New("row batch exceeds 32 MiB; use streaming or narrow the dataset")
		}
		items = append(items, item)
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return items, next, nil
}

// PendingRowsCursor preserves every possibly ingested identity, but deliberately
// invalidates watermarks so retries reconcile rather than skip partial batches.
func PendingRowsCursor(prior *types.SyncCursor, items []types.FetchedItem) (*types.SyncCursor, error) {
	state, err := rowState(prior)
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		if !item.IsDeleted {
			state.Records[item.ExternalID] = rowRecord{Resource: item.SourceResourceID}
		}
	}
	if len(state.Records) > rowPendingLimit {
		return nil, errors.New("pending database row state exceeds supported bound")
	}
	state.Reconciled = time.Time{}
	state.ConfigHash = ""
	return rowCursor(state, time.Time{}), nil
}

// Persist pending identities before emitting each bounded page. Only the final
// checkpoint advances watermarks and commits successful deletion reconciliation.
func (c *Connector) fetchRowStream(ctx context.Context, cfg *types.DataSourceConfig, cursor *types.SyncCursor, full bool, h datasource.StreamHandler) (*types.SyncCursor, error) {
	pending := cursor
	batch := make([]types.FetchedItem, 0, 100)
	batchBytes := 0
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		next, err := PendingRowsCursor(pending, batch)
		if err != nil {
			return err
		}
		if err := h.Checkpoint(ctx, next); err != nil {
			return err
		}
		pending = next
		for _, item := range batch {
			if err := h.Emit(ctx, item); err != nil {
				return err
			}
		}
		batch = batch[:0]
		batchBytes = 0
		return nil
	}
	next, err := c.walkRows(ctx, cfg, cursor, full, 0, func(item types.FetchedItem) error {
		batch = append(batch, item)
		batchBytes += len(item.Content) + len(item.Title)
		for key, value := range item.Metadata {
			batchBytes += len(key) + len(value)
		}
		if len(batch) == 100 || batchBytes >= 2<<20 {
			return flush()
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := flush(); err != nil {
		return nil, err
	}
	if err := h.Checkpoint(ctx, next); err != nil {
		return nil, err
	}
	return next, nil
}

func (c *Connector) previewRows(ctx context.Context, cfg *types.DataSourceConfig) (*datasource.RowPreview, error) {
	result := &datasource.RowPreview{Items: []types.FetchedItem{}}
	_, err := c.walkRows(ctx, cfg, nil, true, rowPreviewLimit+1, func(item types.FetchedItem) error {
		if len(result.Items) < rowPreviewLimit {
			result.Items = append(result.Items, item)
		} else {
			result.Truncated = true
		}
		return nil
	})
	return result, err
}

// PreviewRows returns up to 20 rendered documents without advancing sync state.
func (c *Connector) PreviewRows(ctx context.Context, cfg *types.DataSourceConfig) (*datasource.RowPreview, error) {
	return c.previewRows(ctx, cfg)
}

func (c *Connector) walkRows(ctx context.Context, cfg *types.DataSourceConfig, cursor *types.SyncCursor, full bool, previewLimit int, emit func(types.FetchedItem) error) (*types.SyncCursor, error) {
	e, password, err := c.allowedEndpoint(ctx, cfg)
	if err != nil {
		return nil, err
	}
	settings, err := parseRowSettings(cfg)
	if err != nil {
		return nil, err
	}
	if err := validateRowMappings(c.resourcePrefix, settings); err != nil {
		return nil, err
	}
	resourceIDs, err := DatabaseScope(cfg, false)
	if err != nil {
		return nil, err
	}
	prior, err := rowState(cursor)
	if err != nil {
		return nil, err
	}
	mappings := map[string]RowMapping{}
	for _, m := range settings.Mappings {
		mappings[m.ResourceID] = m
	}
	selected := map[string]bool{}
	for _, resourceID := range resourceIDs {
		if selected[resourceID] {
			return nil, errors.New("row sync requires unique table resources")
		}
		if _, ok := mappings[resourceID]; !ok {
			return nil, errors.New("every selected table requires a row mapping")
		}
		selected[resourceID] = true
	}
	// Resolve the selectable tables from the live catalog so no static
	// table/column policy is needed.
	introspectCtx, cancelIntrospect := context.WithTimeout(ctx, 15*time.Second)
	e, err = c.selectedTables(introspectCtx, e, password, resourceIDs)
	cancelIntrospect()
	if err != nil {
		return nil, err
	}
	approved := c.resources(e)
	raw, _ := json.Marshal(struct {
		RenderVersion int
		Mappings      []RowMapping
		Selected      []string
		Address       string
		Database      string
	}{2, settings.Mappings, resourceIDs, e.Address, e.Database})
	configHash := hex.EncodeToString(sha256Sum(raw))
	now := time.Now().UTC()
	reconcile := full || prior.ConfigHash != configHash || prior.Reconciled.IsZero() ||
		now.Sub(prior.Reconciled) >= time.Duration(settings.ReconcileInterval)*time.Second
	next := rowSyncState{Version: 1, ConfigHash: configHash, Reconciled: prior.Reconciled,
		Watermarks: map[string]time.Time{}, Records: map[string]rowRecord{}}
	for resource, stamp := range prior.Watermarks {
		if selected[resource] {
			next.Watermarks[resource] = stamp
		}
	}
	for key, record := range prior.Records {
		if selected[record.Resource] {
			next.Records[key] = record
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	db, tx, err := c.openReadOnly(ctx, e, password)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	defer tx.Rollback()
	if c.isMySQL() {
		if _, err := tx.ExecContext(ctx, "SET time_zone = '+00:00'"); err != nil {
			return nil, errors.New("could not set database sync session time zone to UTC")
		}
	}
	// Preflight every selected mapping, not just the first table.
	columnKinds := make(map[string]map[string]string, len(resourceIDs))
	for _, resource := range resourceIDs {
		t := approved[resource]
		t.Columns, _ = mappings[resource].columns()
		approved[resource] = t
		kinds, err := c.inspectRowColumns(ctx, tx, t, mappings[resource])
		if err != nil {
			return nil, err
		}
		columnKinds[resource] = kinds
	}
	seen := map[string]bool{}
	scanned := 0
	for _, resource := range resourceIDs {
		m, t := mappings[resource], approved[resource]
		scanAll := reconcile || m.UpdatedAt == "" || prior.Watermarks[resource].IsZero()
		var lower time.Time
		if !scanAll {
			// Replay the boundary timestamp so equal-timestamp edits are not lost.
			lower = prior.Watermarks[resource]
		} else {
			next.Watermarks[resource] = time.Time{}
			for key, record := range next.Records {
				if record.Resource == resource {
					delete(next.Records, key)
				}
			}
		}
		position := rowPosition{}
		for {
			query, args := c.rowQuery(t, m, lower, position, settings.PageSize)
			rows, err := tx.QueryContext(ctx, query, args...)
			if err != nil {
				return nil, errors.New("approved database row query failed")
			}
			count := 0
			for rows.Next() {
				count++
				scanned++
				if scanned > settings.MaxRows && previewLimit == 0 {
					_ = rows.Close()
					return nil, errors.New("database row scan exceeds max_rows; narrow the approved dataset")
				}
				values := make([]any, len(t.Columns))
				ptrs := make([]any, len(values))
				for i := range values {
					ptrs[i] = &values[i]
				}
				if err := rows.Scan(ptrs...); err != nil {
					_ = rows.Close()
					return nil, errors.New("could not read approved database row")
				}
				data := map[string]any{}
				for i, name := range t.Columns {
					data[name] = values[i]
				}
				item, digest, err := renderRow(m, data, columnKinds[resource], c.isMySQL())
				if err != nil {
					_ = rows.Close()
					return nil, err
				}
				if seen[item.ExternalID] {
					_ = rows.Close()
					return nil, errors.New("row scan returned a duplicate primary key")
				}
				seen[item.ExternalID] = true
				_, key, _ := rowKey(data[m.PrimaryKey])
				position = rowPosition{Key: key, Timestamp: item.UpdatedAt}
				if item.UpdatedAt.After(next.Watermarks[resource]) {
					next.Watermarks[resource] = item.UpdatedAt
				}
				old, existed := prior.Records[item.ExternalID]
				if full || !existed || old.Hash != digest {
					if err := emit(item); err != nil {
						_ = rows.Close()
						return nil, err
					}
				}
				// Tombstones need no stored hash: repeated logical deletes are safe.
				if item.IsDeleted {
					delete(next.Records, item.ExternalID)
				} else {
					next.Records[item.ExternalID] = rowRecord{Resource: resource, Hash: digest}
				}
				if len(next.Records) > rowPendingLimit {
					_ = rows.Close()
					return nil, errors.New("database row cursor state exceeds supported bound")
				}
				if previewLimit > 0 && scanned >= previewLimit {
					_ = rows.Close()
					return nil, nil
				}
			}
			err = rows.Err()
			_ = rows.Close()
			if err != nil {
				return nil, errors.New("database row scan did not complete")
			}
			if count < settings.PageSize {
				break
			}
		}
		if scanAll {
			for key, record := range prior.Records {
				if record.Resource == resource && !seen[key] {
					if err := emit(types.FetchedItem{ExternalID: key, SourceResourceID: resource, IsDeleted: true}); err != nil {
						return nil, err
					}
					delete(next.Records, key)
				}
			}
		}
	}
	for key, record := range prior.Records {
		if !selected[record.Resource] {
			if err := emit(types.FetchedItem{ExternalID: key, SourceResourceID: record.Resource, IsDeleted: true}); err != nil {
				return nil, err
			}
		}
	}
	if reconcile {
		next.Reconciled = now
	}
	if len(next.Records) > settings.MaxRows {
		return nil, errors.New("database row identity state exceeds max_rows; reconcile or narrow the dataset")
	}
	return rowCursor(next, now), nil
}
