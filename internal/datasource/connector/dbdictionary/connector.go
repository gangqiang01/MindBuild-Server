package dbdictionary

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Tencent/WeKnora/internal/datasource"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/utils"
)

// Restrict exported identifiers to a subset that can safely be rendered in Markdown.
var identifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,62}$`)

var sensitiveColumn = regexp.MustCompile(`(?i)(password|passwd|secret|token|credential|private_?key|api_?key|authorization|access_?key|ssn|social_?security|credit_?card|card_?number|cvv)`)

type table struct {
	Schema        string              `json:"schema"`
	Name          string              `json:"name"`
	Columns       []string            `json:"columns"`
	ColumnTypes   map[string]string   `json:"-"`
	VirtualFields []VirtualField      `json:"-"`
	JSONKeys      map[string][]string `json:"-"`
}

func (t table) label() string { return t.Schema + "." + t.Name }

type columnRef struct {
	Schema string `json:"schema"`
	Table  string `json:"table"`
	Column string `json:"column"`
}

func (r columnRef) tableLabel() string { return r.Schema + "." + r.Table }
func (r columnRef) label() string      { return r.tableLabel() + "." + r.Column }

type relationship struct {
	From        columnRef `json:"from"`
	To          columnRef `json:"to"`
	Description string    `json:"description,omitempty"`
}

type endpoint struct {
	Address       string         `json:"-"`
	TLS           bool           `json:"-"`
	Tables        []table        `json:"-"`
	Relationships []relationship `json:"-"`
	Database      string         `json:"-"`
	Username      string         `json:"-"`
}

type Connector struct {
	kind, resourcePrefix string
	open                 func(context.Context, endpoint, string) (catalog, error)
}

type catalog struct {
	tables       func(context.Context) ([]table, error)
	columns      func(context.Context, table) ([]column, error)
	queryColumns func(context.Context, table) ([]column, error)
	columnTypes  func(context.Context, table) ([]column, error)
	foreignKeys  func(context.Context) ([]relationship, error)
	close        func()
}

// Catalog discovery bounds: a workspace data source is not a database
// administration tool, so the introspected schema is capped hard.
const (
	maxDiscoveredTables  = 500
	maxDiscoveredColumns = 200
)

var _ datasource.FullSyncWithCursor = (*Connector)(nil)
var _ datasource.Connector = (*Connector)(nil)

func NewPostgresConnector() *Connector {
	return &Connector{kind: types.ConnectorTypePostgresDictionary, resourcePrefix: "pgdict:", open: openPostgres}
}

func NewMySQLConnector() *Connector {
	return &Connector{kind: types.ConnectorTypeMySQLDictionary, resourcePrefix: "mysqldict:", open: openMySQL}
}

func NewPostgresDatabaseConnector() *Connector {
	return &Connector{kind: types.ConnectorTypePostgresDatabase, resourcePrefix: "pgrow:", open: openPostgres}
}

func NewMySQLDatabaseConnector() *Connector {
	return &Connector{kind: types.ConnectorTypeMySQLDatabase, resourcePrefix: "mysqlrow:", open: openMySQL}
}

func (c *Connector) Type() string { return c.kind }

// allowedEndpoint is the single network gate for every database connection.
// The only egress control is the workspace SSRF allowlist (the same
// ssrf.whitelist system setting maintained by workspace admins): the host
// must be a private IP and present in that allowlist. There is no separate
// deployment policy, table/column pre-approval, TLS name pinning or account
// restriction. Read-only enforcement happens at the connection and SQL
// parser layers instead.
func (c *Connector) allowedEndpoint(_ context.Context, cfg *types.DataSourceConfig) (endpoint, string, error) {
	if cfg == nil || (types.IsDatabaseDictionary(c.kind) && len(cfg.Settings) != 0) {
		return endpoint{}, "", errors.New("invalid database source configuration")
	}
	credentials := cfg.Credentials
	password, _ := credentials["password"].(string)
	if password == "" {
		return endpoint{}, "", errors.New("database password is required")
	}
	// ssl is optional; every other field is required. No further credential
	// keys are accepted so the encrypted config stays a closed schema.
	if len(credentials) != 5 && len(credentials) != 6 {
		return endpoint{}, "", errors.New("provide host, port, database, username and password")
	}
	host, hostOK := credentials["host"].(string)
	port, portOK := credentials["port"].(string)
	database, databaseOK := credentials["database"].(string)
	username, usernameOK := credentials["username"].(string)
	if !hostOK || !portOK || !databaseOK || !usernameOK ||
		host == "" || host != strings.TrimSpace(host) || database == "" || database != strings.TrimSpace(database) ||
		username == "" || username != strings.TrimSpace(username) || !identifier.MatchString(database) || !identifier.MatchString(username) {
		return endpoint{}, "", errors.New("invalid database connection fields")
	}
	address, err := netip.ParseAddr(host)
	if err != nil || !address.IsPrivate() || address.Zone() != "" {
		return endpoint{}, "", errors.New("database host must be a private IP address in the workspace SSRF allowlist")
	}
	if !utils.IsSSRFWhitelisted(host) {
		return endpoint{}, "", errors.New("database connection denied: host is not in the workspace SSRF allowlist")
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return endpoint{}, "", errors.New("database port is invalid")
	}
	useTLS := false
	for key, value := range credentials {
		switch key {
		case "host", "port", "database", "username", "password":
			// Required keys, validated individually above.
		case "ssl":
			flag, ok := value.(string)
			if !ok {
				return endpoint{}, "", errors.New("database ssl flag must be a string")
			}
			useTLS, err = strconv.ParseBool(flag)
			if err != nil {
				return endpoint{}, "", errors.New("database ssl flag is invalid")
			}
		default:
			return endpoint{}, "", errors.New("invalid database connection credential")
		}
	}
	return endpoint{
		Address:  net.JoinHostPort(host, port),
		TLS:      useTLS,
		Database: database,
		Username: username,
	}, password, nil
}

// discoverTables opens a connection and introspects every table the
// configured account can SELECT. System schemas are excluded. The result
// replaces the former administrator-authored table/column policy.
func (c *Connector) discoverTables(ctx context.Context, e endpoint, password string) ([]table, error) {
	conn, err := c.open(ctx, e, password)
	if err != nil {
		return nil, err
	}
	defer conn.close()
	tables, err := conn.tables(ctx)
	if err != nil {
		return nil, err
	}
	if len(tables) > maxDiscoveredTables {
		return nil, errors.New("database schema exceeds the supported table limit")
	}
	return tables, nil
}

// selectedTables introspects the live catalog and keeps only the explicitly
// selected resources, rejecting unknown or duplicate selections.
func (c *Connector) selectedTables(ctx context.Context, e endpoint, password string, resourceIDs []string) (endpoint, error) {
	tables, err := c.discoverTables(ctx, e, password)
	if err != nil {
		return e, err
	}
	return c.selectTableResources(e, tables, resourceIDs)
}

func (c *Connector) selectTableResources(e endpoint, tables []table, resourceIDs []string) (endpoint, error) {
	if len(tables) > maxDiscoveredTables {
		return e, errors.New("database schema exceeds the supported table limit")
	}
	available := c.resources(endpoint{Tables: tables})
	seen := map[string]bool{}
	out := make([]table, 0, len(resourceIDs))
	for _, resourceID := range resourceIDs {
		t, ok := available[resourceID]
		if !ok || seen[resourceID] {
			return e, errors.New("invalid or unknown database table resource")
		}
		seen[resourceID] = true
		out = append(out, t)
	}
	e.Tables = out
	return e, nil
}

// pinnedDial refuses every destination except the approved host:port so a
// driver-level redirect or hostname re-resolution cannot escape the allowlist.
func pinnedDial(address string) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if network != "tcp" || addr != address {
			return nil, errors.New("database dial target is not approved")
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
}

func (c *Connector) Validate(ctx context.Context, cfg *types.DataSourceConfig) error {
	target, password, err := c.allowedEndpoint(ctx, cfg)
	if err != nil {
		return err
	}
	if !types.IsDatabaseDictionary(c.kind) {
		if _, err := parseRowSettings(cfg); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// Introspection proves connectivity and catalog read access in one step,
	// and validates any pre-selected resource IDs against the live schema.
	target, err = c.selectedTables(ctx, target, password, cfg.ResourceIDs)
	if err != nil {
		return err
	}
	if !types.IsDatabaseDictionary(c.kind) {
		settings, err := parseRowSettings(cfg)
		if err != nil {
			return err
		}
		for _, query := range []bool{false, true} {
			enabled := settings.SyncEnabled
			if query {
				enabled = settings.QueryEnabled
			}
			if enabled == nil || *enabled {
				if _, err := DatabaseScope(cfg, query); err != nil {
					return err
				}
			}
		}
		if settings.SyncEnabled != nil && !*settings.SyncEnabled {
			return nil
		}
		if err := validateRowMappings(c.resourcePrefix, settings); err != nil {
			return err
		}
		syncIDs, err := DatabaseScope(cfg, false)
		if err != nil {
			return err
		}
		mapped := make(map[string]bool, len(settings.Mappings))
		for _, m := range settings.Mappings {
			mapped[m.ResourceID] = true
		}
		for _, id := range syncIDs {
			if !mapped[id] {
				return errors.New("every selected sync table requires a row mapping")
			}
		}
		db, tx, err := c.openReadOnly(ctx, target, password)
		if err != nil {
			return err
		}
		defer db.Close()
		defer tx.Rollback()
		available := c.resources(target)
		for _, m := range settings.Mappings {
			t, ok := available[m.ResourceID]
			if !ok {
				return errors.New("row mapping references an unknown table resource")
			}
			if _, err := c.inspectRowColumns(ctx, tx, t, m); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *Connector) resources(e endpoint) map[string]table {
	out := make(map[string]table, len(e.Tables))
	for _, t := range e.Tables {
		out[c.resourcePrefix+t.label()] = t
	}
	return out
}

func (c *Connector) ListResources(ctx context.Context, cfg *types.DataSourceConfig, parentID string) ([]types.Resource, error) {
	target, password, err := c.allowedEndpoint(ctx, cfg)
	if err != nil {
		return nil, err
	}
	out := []types.Resource{}
	if parentID == "" {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		conn, err := c.open(ctx, target, password)
		if err != nil {
			return nil, err
		}
		defer conn.close()
		tables, err := conn.tables(ctx)
		if err != nil {
			return nil, err
		}
		if len(tables) > maxDiscoveredTables {
			return nil, errors.New("database schema exceeds the supported table limit")
		}
		var foreignKeys []relationship
		if !types.IsDatabaseDictionary(c.kind) && conn.foreignKeys != nil {
			discovered, err := conn.foreignKeys(ctx)
			if err != nil {
				return nil, err
			}
			foreignKeys = visibleForeignKeys(tables, discovered)
		}
		for resourceID, t := range c.resources(endpoint{Tables: tables}) {
			resource := types.Resource{ExternalID: resourceID, Name: t.label(), Type: "table"}
			if !types.IsDatabaseDictionary(c.kind) {
				sensitive := []string{}
				for _, name := range t.Columns {
					if sensitiveColumn.MatchString(name) {
						sensitive = append(sensitive, name)
					}
				}
				tableKeys := make([]relationship, 0)
				for _, rel := range foreignKeys {
					if rel.From.tableLabel() == t.label() {
						tableKeys = append(tableKeys, rel)
					}
				}
				resource.Metadata = map[string]interface{}{"columns": t.Columns, "column_types": t.ColumnTypes, "sensitive_columns": sensitive, "foreign_keys": tableKeys}
			}
			out = append(out, resource)
		}
		slices.SortFunc(out, func(a, b types.Resource) int { return strings.Compare(a.Name, b.Name) })
	}
	return out, nil
}

func (c *Connector) ResolveResourceAncestors(ctx context.Context, cfg *types.DataSourceConfig, _ []string) ([]string, error) {
	_, _, err := c.allowedEndpoint(ctx, cfg)
	return nil, err
}

type column struct {
	Name string
	Type string
}

func render(t table, columns []column, links []string) []byte {
	var out strings.Builder
	fmt.Fprintf(&out, "# %s\n\n## Approved columns\n\n", t.label())
	for _, c := range columns {
		fmt.Fprintf(&out, "- `%s`: `%s`\n", c.Name, c.Type)
	}
	if len(links) != 0 {
		out.WriteString("\n## Administrator-approved relationships\n\n")
		for _, link := range links {
			fmt.Fprintf(&out, "- %s\n", link)
		}
	}
	return []byte(out.String())
}

func snapshot(e endpoint, tables map[string]table, cols map[string][]column, cursor *types.SyncCursor, full bool) ([]types.FetchedItem, *types.SyncCursor) {
	prior := map[string]any{}
	if cursor != nil && cursor.ConnectorCursor != nil {
		prior = cursor.ConnectorCursor
	}
	next := &types.SyncCursor{LastSyncTime: time.Now().UTC(), ConnectorCursor: map[string]any{}}
	available := map[string]bool{}
	for id, t := range tables {
		for _, c := range cols[id] {
			available[t.label()+"."+c.Name] = true
		}
	}
	links := map[string][]string{}
	for _, r := range e.Relationships {
		if available[r.From.label()] && available[r.To.label()] {
			link := fmt.Sprintf("`%s` → `%s`", r.From.label(), r.To.label())
			links[r.From.tableLabel()] = append(links[r.From.tableLabel()], link)
			if r.To.tableLabel() != r.From.tableLabel() {
				links[r.To.tableLabel()] = append(links[r.To.tableLabel()], link)
			}
		}
	}

	var items []types.FetchedItem
	for id, t := range tables {
		if len(cols[id]) == 0 {
			continue
		}
		related := links[t.label()]
		slices.Sort(related)
		body := render(t, cols[id], slices.Compact(related))
		sum := sha256.Sum256(body)
		digest := hex.EncodeToString(sum[:])
		next.ConnectorCursor[id] = digest
		if old, _ := prior[id].(string); full || old != digest {
			items = append(items, types.FetchedItem{
				ExternalID: id, SourceResourceID: id, Title: t.label(),
				FileName: t.label() + ".md", Content: body, ContentType: "text/markdown",
			})
		}
	}
	for id := range prior {
		if _, present := next.ConnectorCursor[id]; !present {
			items = append(items, types.FetchedItem{ExternalID: id, IsDeleted: true})
		}
	}
	slices.SortFunc(items, func(a, b types.FetchedItem) int { return strings.Compare(a.ExternalID, b.ExternalID) })
	return items, next
}

func (c *Connector) fetch(ctx context.Context, cfg *types.DataSourceConfig, cursor *types.SyncCursor, full bool) ([]types.FetchedItem, *types.SyncCursor, error) {
	if !types.IsDatabaseDictionary(c.kind) {
		return c.fetchRows(ctx, cfg, cursor, full)
	}
	e, password, err := c.allowedEndpoint(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	e, err = c.selectedTables(ctx, e, password, cfg.ResourceIDs)
	if err != nil {
		return nil, nil, err
	}
	conn, err := c.open(ctx, e, password)
	if err != nil {
		return nil, nil, err
	}
	defer conn.close()
	tables, cols := map[string]table{}, map[string][]column{}
	approved := c.resources(e)
	for _, resourceID := range cfg.ResourceIDs {
		t, ok := approved[resourceID]
		if _, alreadyLoaded := tables[resourceID]; !ok || alreadyLoaded {
			continue
		}
		tables[resourceID] = t
		cols[resourceID], err = conn.columns(ctx, t)
		if err != nil {
			return nil, nil, err
		}
	}
	items, next := snapshot(e, tables, cols, cursor, full)
	return items, next, nil
}

// QuerySchema introspects the live catalog for every selected table. No
// role/query profile gate remains: workspace membership is enforced by the
// service layer, and all sessions are read-only.
func (c *Connector) QuerySchema(ctx context.Context, cfg *types.DataSourceConfig) ([]types.Resource, error) {
	ids, err := DatabaseScope(cfg, true)
	if err != nil {
		return nil, err
	}
	e, password, err := c.allowedEndpoint(ctx, cfg)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	mappings := map[string]RowMapping{}
	queryMappings := map[string]QueryMapping{}
	var relationships []relationship
	if !types.IsDatabaseDictionary(c.kind) {
		settings, err := parseRowSettings(cfg)
		if err != nil {
			return nil, err
		}
		for _, mapping := range settings.Mappings {
			selected := make(map[string]bool, len(mapping.SelectedColumns))
			for _, name := range mapping.SelectedColumns {
				selected[name] = true
			}
			if err := validateColumnEnums(mapping, selected); err != nil {
				return nil, err
			}
			mappings[mapping.ResourceID] = mapping
		}
		for _, mapping := range settings.QueryMappings {
			queryMappings[mapping.ResourceID] = mapping
		}
		relationships = settings.Relationships
	}
	e, err = c.selectedQueryTables(ctx, e, password, ids, queryMappings)
	if err != nil {
		return nil, err
	}
	e = c.attachRelationships(e, relationships)
	var result []types.Resource
	for resourceID, t := range c.resources(e) {
		if len(t.Columns) == 0 {
			continue
		}
		descriptions := map[string]string{}
		enums := map[string][]ColumnEnum{}
		mapping := mappings[resourceID]
		for _, name := range mapping.SelectedColumns {
			description, ok := mapping.ColumnDescriptions[name]
			if ok && slices.Contains(t.Columns, name) && identifier.MatchString(name) &&
				!sensitiveColumn.MatchString(name) && len(description) <= 1024 {
				descriptions[name] = description
			}
			if entries, ok := mapping.ColumnEnums[name]; ok && slices.Contains(t.Columns, name) &&
				identifier.MatchString(name) && !sensitiveColumn.MatchString(name) {
				enums[name] = entries
			}
		}
		queryMapping := queryMappings[resourceID]
		for name, description := range queryMapping.ColumnDescriptions {
			if slices.Contains(t.Columns, name) {
				descriptions[name] = description
			}
		}
		for name, entries := range queryMapping.ColumnEnums {
			if slices.Contains(t.Columns, name) {
				enums[name] = entries
			}
		}
		cols := make([]string, len(t.Columns))
		copy(cols, t.Columns)
		colTypes := make(map[string]string, len(t.ColumnTypes)+len(queryMapping.Fields))
		for name, kind := range t.ColumnTypes {
			colTypes[name] = kind
		}
		for _, vf := range queryMapping.Fields {
			if validateVirtualField(vf, nil) != nil || slices.Contains(cols, vf.Name) {
				continue
			}
			cols = append(cols, vf.Name)
			colTypes[vf.Name] = string(vf.Type)
		}
		tableRels := make([]string, 0)
		for _, r := range e.Relationships {
			if r.From.tableLabel() == t.label() || r.To.tableLabel() == t.label() {
				label := r.From.label() + " → " + r.To.label()
				if r.Description != "" {
					label += " (" + r.Description + ")"
				}
				tableRels = append(tableRels, label)
			}
		}
		result = append(result, types.Resource{ExternalID: resourceID, Name: t.label(), Type: "table",
			Metadata: map[string]interface{}{"columns": cols, "column_types": colTypes,
				"description": queryMapping.Description, "column_descriptions": descriptions, "column_enums": enums, "relationships": tableRels,
				"json_keys": t.JSONKeys, "json_key_descriptions": queryMapping.JSONKeyDescriptions}})
	}
	slices.SortFunc(result, func(a, b types.Resource) int { return strings.Compare(a.Name, b.Name) })
	return result, nil
}

// attachRelationships keeps only the configured relationships whose both
// endpoints are among the selected query tables and attaches them to the
// endpoint so the query parser (querySpec.join) can gate multi-table JOINs on
// the administrator-approved whitelist. Relationships referencing unselected
// tables are dropped, so the LLM cannot reach a table outside its query scope.
func (c *Connector) attachRelationships(e endpoint, rels []relationship) endpoint {
	if len(rels) == 0 {
		return e
	}
	selected := make(map[string]bool, len(e.Tables))
	for _, t := range e.Tables {
		selected[t.label()] = true
	}
	filtered := make([]relationship, 0, len(rels))
	for _, r := range rels {
		if selected[r.From.tableLabel()] && selected[r.To.tableLabel()] {
			filtered = append(filtered, r)
		}
	}
	e.Relationships = filtered
	return e
}

func (c *Connector) FetchAll(ctx context.Context, cfg *types.DataSourceConfig, ids []string) ([]types.FetchedItem, error) {
	items, _, err := c.FetchAllFromCursor(ctx, cfg, ids, nil)
	return items, err
}

func (c *Connector) FetchAllFromCursor(ctx context.Context, cfg *types.DataSourceConfig, ids []string, cursor *types.SyncCursor) ([]types.FetchedItem, *types.SyncCursor, error) {
	if cfg == nil {
		return nil, nil, datasource.ErrInvalidConfig
	}
	selected := *cfg
	selected.ResourceIDs = ids
	return c.fetch(ctx, &selected, cursor, true)
}

func (c *Connector) FetchIncremental(ctx context.Context, cfg *types.DataSourceConfig, cursor *types.SyncCursor) ([]types.FetchedItem, *types.SyncCursor, error) {
	return c.fetch(ctx, cfg, cursor, false)
}
