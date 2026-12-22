package dbdictionary

import (
	"context"
	"net"
	"os"
	"testing"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/utils"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

// useSSRFWhitelist installs the given entries as the active whitelist for
// the test and resets it afterwards. The connector reads the same global
// ssrf.whitelist setting as the rest of the SSRF machinery.
func useSSRFWhitelist(t *testing.T, raw string) {
	t.Helper()
	utils.SetSSRFWhitelistFromRaw(raw)
	t.Cleanup(func() { utils.SetSSRFWhitelistFromRaw("") })
}

func testCredentials() map[string]any {
	return map[string]any{
		"host": "10.12.34.56", "port": "5432", "database": "support",
		"username": "dictionary_user", "password": "test-only",
	}
}

func TestQuerySchemaJSONRequiresExplicitSubfieldSelection(t *testing.T) {
	useSSRFWhitelist(t, "10.12.34.56")
	for _, mysql := range []bool{false, true} {
		t.Run(map[bool]string{false: "postgres", true: "mysql"}[mysql], func(t *testing.T) {
			c := NewPostgresDatabaseConnector()
			if mysql {
				c = NewMySQLDatabaseConnector()
			}
			kind := "json"
			c.open = func(context.Context, endpoint, string) (catalog, error) {
				return catalog{
					tables: func(context.Context) ([]table, error) {
						return []table{{Schema: "app", Name: "products", Columns: []string{"name", "recommended_devices"}}}, nil
					},
					queryColumns: func(context.Context, table) ([]column, error) {
						return []column{{Name: "name", Type: "text"}}, nil
					},
					columnTypes: func(context.Context, table) ([]column, error) {
						return []column{{Name: "name", Type: "text"}, {Name: "recommended_devices", Type: kind}}, nil
					},
					close: func() {},
				}, nil
			}
			id := c.resourcePrefix + "app.products"
			cfg := &types.DataSourceConfig{Type: c.kind, Credentials: testCredentials(), ResourceIDs: []string{id},
				Settings: map[string]any{"sync_enabled": false, "mappings": []RowMapping{{
					ResourceID: id, PrimaryKey: "name", TitleTemplate: "{{name}}", BodyTemplate: "{{recommended_devices}}",
					SelectedColumns: []string{"recommended_devices"}, JSONKeys: map[string][]string{"recommended_devices": {"name"}},
				}}}}
			schema, err := c.QuerySchema(context.Background(), cfg)
			require.NoError(t, err)
			require.Equal(t, []string{"name"}, schema[0].Metadata["columns"])
			_, _, _, err = c.prepareQuery(context.Background(), cfg, "SELECT recommended_devices FROM app.products")
			require.ErrorContains(t, err, "column_not_allowed")
			mapping := QueryMapping{
				ResourceID: id, ColumnDescriptions: map[string]string{"recommended_devices": "Supported devices"},
				JSONKeys:            map[string][]string{"recommended_devices": {"name", "url", "reason"}},
				JSONKeyDescriptions: map[string]map[string]string{"recommended_devices": {"reason": "Recommendation reason"}},
			}
			cfg.Settings["query_mappings"] = []QueryMapping{mapping}
			schema, err = c.QuerySchema(context.Background(), cfg)
			require.NoError(t, err)
			require.Equal(t, []string{"name", "recommended_devices"}, schema[0].Metadata["columns"])
			require.Equal(t, mapping.JSONKeys, schema[0].Metadata["json_keys"])
			require.Equal(t, mapping.JSONKeyDescriptions, schema[0].Metadata["json_key_descriptions"])
			_, _, _, err = c.prepareQuery(context.Background(), cfg, "SELECT recommended_devices FROM app.products")
			require.NoError(t, err)
			mapping.JSONKeys = map[string][]string{"recommended_devices": {"/specs/options/code", "/labels"}}
			mapping.JSONKeyDescriptions = map[string]map[string]string{"recommended_devices": {"/specs/options/code": "Option code"}}
			cfg.Settings["query_mappings"] = []QueryMapping{mapping}
			schema, err = c.QuerySchema(context.Background(), cfg)
			require.NoError(t, err)
			require.Equal(t, mapping.JSONKeys, schema[0].Metadata["json_keys"])
			require.Equal(t, mapping.JSONKeyDescriptions, schema[0].Metadata["json_key_descriptions"])
			_, _, _, err = c.prepareQuery(context.Background(), cfg, "SELECT recommended_devices FROM app.products")
			require.NoError(t, err)
			kind = "blob"
			_, err = c.QuerySchema(context.Background(), cfg)
			require.ErrorContains(t, err, "readable JSON/JSONB")
			mapping.JSONKeys = map[string][]string{"recommended_devices": {"api_token"}}
			cfg.Settings["query_mappings"] = []QueryMapping{mapping}
			_, err = parseRowSettings(cfg)
			require.ErrorContains(t, err, "non-sensitive identifiers")
		})
	}
}

func TestValidateQueryOnlyWithEmptyFieldMapping(t *testing.T) {
	useSSRFWhitelist(t, "10.12.34.56")
	connector := NewPostgresDatabaseConnector()
	connector.open = func(context.Context, endpoint, string) (catalog, error) {
		return catalog{
			tables: func(context.Context) ([]table, error) {
				return []table{{Schema: "public", Name: "devices", Columns: []string{"id"}}}, nil
			},
			close: func() {},
		}, nil
	}
	cfg := &types.DataSourceConfig{
		Type: types.ConnectorTypePostgresDatabase, Credentials: testCredentials(),
		ResourceIDs: []string{"pgrow:public.devices"},
		Settings: map[string]any{
			"query_enabled": true, "sync_enabled": false,
			"query_resource_ids": []string{"pgrow:public.devices"},
			"sync_resource_ids":  []string{"pgrow:public.devices"},
			"mappings": []any{map[string]any{
				"resource_id": "pgrow:public.devices", "primary_key": "", "updated_at": "", "deleted_column": "",
				"title_template": "", "body_template": "", "metadata_columns": []string{},
				"selected_columns": []string{}, "column_descriptions": map[string]string{},
			}},
		},
	}
	require.NoError(t, connector.Validate(context.Background(), cfg))
}

func TestQuerySchemaUsesIndependentScope(t *testing.T) {
	useSSRFWhitelist(t, "10.12.34.56")
	opens := 0
	connector := NewPostgresDatabaseConnector()
	connector.open = func(context.Context, endpoint, string) (catalog, error) {
		opens++
		return catalog{
			tables: func(context.Context) ([]table, error) {
				return []table{
					{Schema: "public", Name: "orders", Columns: []string{"id", "title", "password", "address"}},
					{Schema: "public", Name: "docs", Columns: []string{"id"}},
				}, nil
			},
			queryColumns: func(_ context.Context, selected table) ([]column, error) {
				require.Equal(t, "orders", selected.Name)
				return []column{{Name: "id", Type: "int8"}, {Name: "title", Type: "text"}, {Name: "password", Type: "text"}}, nil
			},
			close: func() {},
		}, nil
	}
	cfg := &types.DataSourceConfig{
		Type: types.ConnectorTypePostgresDatabase, Credentials: testCredentials(),
		ResourceIDs: []string{"pgrow:public.orders", "pgrow:public.docs"},
		Settings: map[string]any{
			"sync_enabled": false, "query_resource_ids": []string{"pgrow:public.orders"},
		},
	}
	require.NoError(t, connector.Validate(context.Background(), cfg))
	resources, err := connector.QuerySchema(context.Background(), cfg)
	require.NoError(t, err)
	require.Len(t, resources, 1)
	require.Equal(t, "pgrow:public.orders", resources[0].ExternalID)
	require.Equal(t, []string{"id", "title"}, resources[0].Metadata["columns"])
	require.Equal(t, map[string]string{"id": "int8", "title": "text"}, resources[0].Metadata["column_types"])

	cfg.Settings["mappings"] = []RowMapping{{
		ResourceID:      "pgrow:public.orders",
		SelectedColumns: []string{"title", "password", "missing", "address"},
		ColumnDescriptions: map[string]string{
			"title": "Order title", "password": "Secret", "missing": "Not in catalog", "id": "Not selected", "address": "Binary address",
		},
	}}
	resources, err = connector.QuerySchema(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"title": "Order title"}, resources[0].Metadata["column_descriptions"])
	cfg.Settings["mappings"] = []RowMapping{{
		ResourceID: "pgrow:public.orders", SelectedColumns: []string{"title", "missing"},
		ColumnEnums: map[string][]ColumnEnum{"title": {{Value: "0", Label: "Failed"}}, "missing": {{Value: "1", Label: "Unknown"}}},
	}}
	resources, err = connector.QuerySchema(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, map[string][]ColumnEnum{"title": {{Value: "0", Label: "Failed"}}}, resources[0].Metadata["column_enums"])
	cfg.Settings["mappings"] = []RowMapping{{ResourceID: "pgrow:public.orders",
		ColumnEnums: map[string][]ColumnEnum{"password": {{Value: "0", Label: "Secret"}}}}}
	_, err = connector.QuerySchema(context.Background(), cfg)
	require.Error(t, err)

	cfg.Settings["mappings"] = []RowMapping{{
		ResourceID: "pgrow:public.orders", SelectedColumns: []string{"title"},
		ColumnDescriptions: map[string]string{"title": "Old sync title"},
		ColumnEnums:        map[string][]ColumnEnum{"title": {{Value: "0", Label: "Old meaning"}}},
	}}
	cfg.Settings["query_mappings"] = []QueryMapping{{
		ResourceID: "pgrow:public.orders", Description: "Customer orders",
		ColumnDescriptions: map[string]string{"title": "Query title", "missing": "Absent", "address": "Binary"},
		ColumnEnums:        map[string][]ColumnEnum{"title": {{Value: "0", Label: "New meaning"}}},
	}, {
		ResourceID: "pgrow:public.docs", Description: "Not query selected",
	}}
	resources, err = connector.QuerySchema(context.Background(), cfg)
	require.NoError(t, err)
	require.Len(t, resources, 1)
	require.Equal(t, "Customer orders", resources[0].Metadata["description"])
	require.Equal(t, map[string]string{"title": "Query title"}, resources[0].Metadata["column_descriptions"])
	require.Equal(t, map[string][]ColumnEnum{"title": {{Value: "0", Label: "New meaning"}}}, resources[0].Metadata["column_enums"])
	delete(cfg.Settings, "mappings")
	resources, err = connector.QuerySchema(context.Background(), cfg)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"title": "Query title"}, resources[0].Metadata["column_descriptions"])

	cfg.Settings["sync_enabled"] = true
	cfg.Settings["query_enabled"] = false
	previousOpens := opens
	_, err = connector.QuerySchema(context.Background(), cfg)
	require.ErrorIs(t, err, ErrCapabilityDisabled)
	require.Equal(t, previousOpens, opens)
}

func TestValidateQueryDraftReadsCatalogOnly(t *testing.T) {
	useSSRFWhitelist(t, "10.12.34.56")
	for _, mysql := range []bool{false, true} {
		t.Run(map[bool]string{false: "postgres", true: "mysql"}[mysql], func(t *testing.T) {
			connector := NewPostgresDatabaseConnector()
			if mysql {
				connector = NewMySQLDatabaseConnector()
			}
			opens, closes := 0, 0
			connector.open = func(context.Context, endpoint, string) (catalog, error) {
				opens++
				return catalog{
					tables: func(context.Context) ([]table, error) {
						return []table{{Schema: "public", Name: "orders", Columns: []string{"id", "address", "password", "lastupdate"}}}, nil
					},
					queryColumns: func(context.Context, table) ([]column, error) {
						return []column{{Name: "id", Type: "int8"}, {Name: "password", Type: "text"}, {Name: "lastupdate", Type: "timestamp"}}, nil
					},
					close: func() { closes++ },
				}, nil
			}
			cfg := &types.DataSourceConfig{
				Type: connector.kind, Credentials: testCredentials(),
				ResourceIDs: []string{connector.resourcePrefix + "public.orders"},
				Settings:    map[string]any{"sync_enabled": false},
			}
			require.NoError(t, connector.ValidateQueryDraft(context.Background(), cfg, "SELECT id FROM public.orders"))
			require.Equal(t, 1, opens)
			require.Equal(t, 1, closes)
			spec, _, _, err := connector.prepareQuery(context.Background(), cfg, "SELECT * FROM public.orders")
			require.NoError(t, err)
			require.Equal(t, []string{"id", "lastupdate"}, spec.labels)
			require.NotContains(t, spec.text, "address")
			for _, sqlText := range []string{
				"DELETE FROM public.orders",
				"SELECT password FROM public.orders",
				"SELECT address FROM public.orders",
				"SELECT id FROM public.unselected",
				"SELECT id FROM public.orders; SELECT id FROM public.orders",
			} {
				require.Error(t, connector.ValidateQueryDraft(context.Background(), cfg, sqlText), sqlText)
			}
			previous := opens
			cfg.Settings["query_enabled"] = false
			require.Error(t, connector.ValidateQueryDraft(context.Background(), cfg, "SELECT id FROM public.orders"))
			require.Equal(t, previous, opens)
			require.Equal(t, opens, closes)
		})
	}
}

func TestQuerySchemaRequiresReadableColumnMetadata(t *testing.T) {
	useSSRFWhitelist(t, "10.12.34.56")
	for _, unavailable := range []bool{false, true} {
		t.Run(map[bool]string{false: "all columns unsupported", true: "inspection unavailable"}[unavailable], func(t *testing.T) {
			connector := NewPostgresDatabaseConnector()
			connector.open = func(context.Context, endpoint, string) (catalog, error) {
				cat := catalog{
					tables: func(context.Context) ([]table, error) {
						return []table{{Schema: "public", Name: "orders", Columns: []string{"address"}}}, nil
					},
					queryColumns: func(context.Context, table) ([]column, error) { return []column{}, nil },
					close:        func() {},
				}
				if unavailable {
					cat.queryColumns = nil
				}
				return cat, nil
			}
			cfg := &types.DataSourceConfig{Type: connector.kind, Credentials: testCredentials(),
				ResourceIDs: []string{"pgrow:public.orders"}, Settings: map[string]any{"sync_enabled": false}}
			schema, err := connector.QuerySchema(context.Background(), cfg)
			if unavailable {
				require.ErrorContains(t, err, "metadata is unavailable")
			} else {
				require.NoError(t, err)
			}
			require.Empty(t, schema)
		})
	}
}

func TestAllowedEndpointUsesWorkspaceSSRFWhitelist(t *testing.T) {
	connector := NewPostgresConnector()
	ctx := context.Background()
	cfg := &types.DataSourceConfig{Credentials: testCredentials()}

	// No whitelist configured: the connection is refused before any dial.
	utils.SetSSRFWhitelistFromRaw("")
	_, _, err := connector.allowedEndpoint(ctx, cfg)
	require.ErrorContains(t, err, "SSRF allowlist")

	// An unrelated entry does not authorize the target.
	useSSRFWhitelist(t, "172.21.73.80,advrm.advantech.com")
	_, _, err = connector.allowedEndpoint(ctx, cfg)
	require.ErrorContains(t, err, "SSRF allowlist")

	// Exact private-IP membership is the only gate.
	useSSRFWhitelist(t, "172.21.73.80,10.12.34.56")
	target, password, err := connector.allowedEndpoint(ctx, cfg)
	require.NoError(t, err)
	require.Equal(t, "10.12.34.56:5432", target.Address)
	require.False(t, target.TLS)
	require.Equal(t, "support", target.Database)
	require.Equal(t, "dictionary_user", target.Username)
	require.Equal(t, "test-only", password)

	// CIDR entries cover individual hosts too.
	useSSRFWhitelist(t, "10.12.0.0/16")
	target, _, err = connector.allowedEndpoint(ctx, cfg)
	require.NoError(t, err)
	require.Equal(t, "10.12.34.56:5432", target.Address)
}

func TestAllowedEndpointWhitelistDoesNotIncludeConnectorOrLoginFields(t *testing.T) {
	useSSRFWhitelist(t, "10.12.34.56")
	ctx := context.Background()

	for _, connector := range []*Connector{
		NewPostgresConnector(),
		NewMySQLConnector(),
		NewPostgresDatabaseConnector(),
		NewMySQLDatabaseConnector(),
	} {
		credentials := testCredentials()
		credentials["port"] = "6543"
		credentials["database"] = "reporting"
		credentials["username"] = "another_reader"
		credentials["password"] = "another-password"

		target, password, err := connector.allowedEndpoint(ctx, &types.DataSourceConfig{
			Credentials: credentials,
		})
		require.NoError(t, err, connector.Type())
		require.Equal(t, "10.12.34.56:6543", target.Address)
		require.Equal(t, "reporting", target.Database)
		require.Equal(t, "another_reader", target.Username)
		require.Equal(t, "another-password", password)
	}
}

func TestValidateRejectsUnwhitelistedDatabaseHostBeforeOpeningConnection(t *testing.T) {
	useSSRFWhitelist(t, "10.12.34.57")
	opened := false
	connector := &Connector{
		kind: types.ConnectorTypePostgresDictionary,
		open: func(context.Context, endpoint, string) (catalog, error) {
			opened = true
			return catalog{}, nil
		},
	}

	err := connector.Validate(context.Background(), &types.DataSourceConfig{
		Credentials: testCredentials(),
	})
	require.ErrorContains(t, err, "SSRF allowlist")
	require.False(t, opened)
}

func TestAllowedEndpointRejectsInvalidFieldsAndHosts(t *testing.T) {
	connector := NewPostgresConnector()
	useSSRFWhitelist(t, "10.12.34.56,172.21.84.172")
	ctx := context.Background()

	for name, edit := range map[string]func(map[string]any){
		"public ip":           func(c map[string]any) { c["host"] = "8.8.8.8" },
		"dns name":            func(c map[string]any) { c["host"] = "db.example.com" },
		"loopback":            func(c map[string]any) { c["host"] = "127.0.0.1" },
		"bad port":            func(c map[string]any) { c["port"] = "70000" },
		"missing password":    func(c map[string]any) { c["password"] = "" },
		"non-string ssl":      func(c map[string]any) { c["ssl"] = true },
		"malformed ssl flag":  func(c map[string]any) { c["ssl"] = "maybe" },
		"unexpected field":    func(c map[string]any) { c["extra"] = "x" },
		"non-identifier db":   func(c map[string]any) { c["database"] = "support-db" },
		"non-identifier user": func(c map[string]any) { c["username"] = "bad user" },
	} {
		t.Run(name, func(t *testing.T) {
			creds := testCredentials()
			edit(creds)
			_, _, err := connector.allowedEndpoint(ctx, &types.DataSourceConfig{Credentials: creds})
			require.Error(t, err)
		})
	}

	// The SSL checkbox is an optional string flag.
	creds := testCredentials()
	creds["ssl"] = "true"
	target, _, err := connector.allowedEndpoint(ctx, &types.DataSourceConfig{Credentials: creds})
	require.NoError(t, err)
	require.True(t, target.TLS)
}

func TestDictionarySnapshotReconcilesCatalogChanges(t *testing.T) {
	a := table{Schema: "ai", Name: "tickets", Columns: []string{"product_id"}}
	b := table{Schema: "ai", Name: "products", Columns: []string{"id"}}
	e := endpoint{Tables: []table{a, b}, Relationships: []relationship{{
		From: columnRef{"ai", "tickets", "product_id"}, To: columnRef{"ai", "products", "id"},
	}}}
	tables := NewPostgresConnector().resources(e)
	aID, bID := "pgdict:ai.tickets", "pgdict:ai.products"
	cols := map[string][]column{aID: {{Name: "product_id", Type: "int8"}}, bID: {{Name: "id", Type: "int8"}}}
	items, cursor := snapshot(e, tables, cols, nil, false)
	require.Len(t, items, 2)
	require.Contains(t, string(items[1].Content), "`ai.tickets.product_id` → `ai.products.id`")
	items, _ = snapshot(e, tables, cols, cursor, false)
	require.Empty(t, items)
	items, _ = snapshot(e, tables, cols, cursor, true)
	require.Len(t, items, 2)

	delete(cols, bID)
	items, next := snapshot(e, tables, cols, cursor, false)
	require.Len(t, items, 2)
	require.Equal(t, types.FetchedItem{ExternalID: bID, IsDeleted: true}, items[0])
	require.NotContains(t, string(items[1].Content), "ai.products")
	require.NotContains(t, next.ConnectorCursor, bID)
}

func TestDictionaryLocalPostgresCatalog(t *testing.T) {
	socket := os.Getenv("WEKNORA_TEST_DICTIONARY_PG_SOCKET")
	if socket == "" {
		t.Skip("requires a disposable PostgreSQL fixture")
	}
	ctx := context.Background()
	cfg, err := pgx.ParseConfig("user=dictionary_reader dbname=postgres sslmode=disable")
	require.NoError(t, err)
	cfg.Host, cfg.Port = socket, 5432
	cfg.Fallbacks = nil
	cfg.RuntimeParams = map[string]string{"search_path": "pg_catalog", "default_transaction_read_only": "on"}
	conn, err := pgx.ConnectConfig(ctx, cfg)
	require.NoError(t, err)
	defer closeConnection(conn)
	var readOnly bool
	require.NoError(t, conn.QueryRow(ctx, "SHOW default_transaction_read_only").Scan(&readOnly))
	require.True(t, readOnly)
	cols, err := loadPostgresColumns(ctx, conn, table{Schema: "ai", Name: "tickets", Columns: []string{"id", "ungranted"}})
	require.NoError(t, err)
	require.Equal(t, []column{{Name: "id", Type: "int8"}}, cols)
}

func TestMySQLWhitelistGateWithoutFixture(t *testing.T) {
	c := NewMySQLConnector()
	ctx := context.Background()
	cfg := &types.DataSourceConfig{Credentials: map[string]any{
		"host": "10.12.34.56", "port": "3306", "database": "support",
		"username": "dictionary_user", "password": "test-only",
	}}
	utils.SetSSRFWhitelistFromRaw("")
	_, _, err := c.allowedEndpoint(ctx, cfg)
	require.ErrorContains(t, err, "SSRF allowlist")

	useSSRFWhitelist(t, "10.12.34.56")
	target, _, err := c.allowedEndpoint(ctx, cfg)
	require.NoError(t, err)
	require.Equal(t, "10.12.34.56:3306", target.Address)
}

func TestMySQLDictionaryLocalCatalog(t *testing.T) {
	address := os.Getenv("WEKNORA_TEST_DICTIONARY_MYSQL_ADDRESS")
	if address == "" {
		t.Skip("requires a disposable TLS-enabled MySQL-compatible fixture")
	}
	ctx := context.Background()
	host, port, err := net.SplitHostPort(address)
	require.NoError(t, err)
	useSSRFWhitelist(t, host)
	c := NewMySQLConnector()
	id := "mysqldict:support.tickets"
	cfg := &types.DataSourceConfig{
		Credentials: map[string]any{
			"host": host, "port": port, "database": "support",
			"username": "dictionary_reader", "password": "fixture-password", "ssl": "true",
		},
		ResourceIDs: []string{id},
	}
	require.NoError(t, c.Validate(ctx, cfg))
	items, cursor, err := c.FetchIncremental(ctx, cfg, nil)
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.Equal(t, id, items[0].ExternalID)
	require.Equal(t, "# support.tickets\n\n## Approved columns\n\n- `id`: `bigint`\n- `status`: `enum`\n", string(items[0].Content))
	items, _, err = c.FetchIncremental(ctx, cfg, cursor)
	require.NoError(t, err)
	require.Empty(t, items)
}
