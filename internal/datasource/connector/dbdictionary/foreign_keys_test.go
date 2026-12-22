package dbdictionary

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Tencent/WeKnora/internal/types"
	"github.com/stretchr/testify/require"
)

func TestForeignKeyDiscoverySuggestionsRespectVisibleColumns(t *testing.T) {
	useSSRFWhitelist(t, "10.12.34.56")
	for _, mysql := range []bool{false, true} {
		t.Run(map[bool]string{false: "postgres", true: "mysql"}[mysql], func(t *testing.T) {
			connector := NewPostgresDatabaseConnector()
			if mysql {
				connector = NewMySQLDatabaseConnector()
			}
			rel := relationship{
				From: columnRef{Schema: "public", Table: "orders", Column: "customer_id"},
				To:   columnRef{Schema: "public", Table: "customers", Column: "id"},
			}
			keys := []relationship{
				rel, rel,
				{From: rel.From, To: columnRef{Schema: "private", Table: "customers", Column: "id"}},
				{From: columnRef{Schema: "public", Table: "orders", Column: "password"}, To: rel.To},
				{From: columnRef{Schema: "public", Table: "orders", Column: "missing"}, To: rel.To},
			}
			var discoveryErr error
			closed := 0
			connector.open = func(context.Context, endpoint, string) (catalog, error) {
				return catalog{
					tables: func(context.Context) ([]table, error) {
						return []table{
							{Schema: "public", Name: "orders", Columns: []string{"id", "customer_id", "password"}},
							{Schema: "public", Name: "customers", Columns: []string{"id"}},
						}, nil
					},
					queryColumns: func(_ context.Context, selected table) ([]column, error) {
						if selected.Name == "orders" {
							return []column{{Name: "id", Type: "int8"}, {Name: "customer_id", Type: "int8"}}, nil
						}
						return []column{{Name: "id", Type: "int8"}}, nil
					},
					foreignKeys: func(context.Context) ([]relationship, error) { return keys, discoveryErr },
					close:       func() { closed++ },
				}, nil
			}
			cfg := &types.DataSourceConfig{
				Type: connector.kind, Credentials: testCredentials(),
				ResourceIDs: []string{connector.resourcePrefix + "public.orders", connector.resourcePrefix + "public.customers"},
				Settings:    map[string]any{"sync_enabled": false},
			}
			resources, err := connector.ListResources(context.Background(), cfg, "")
			require.NoError(t, err)
			require.Len(t, resources, 2)
			require.Equal(t, []relationship{rel}, resources[1].Metadata["foreign_keys"])
			require.Empty(t, resources[0].Metadata["foreign_keys"])
			require.Equal(t, 1, closed)

			// Discovery is not approval; only saved relationships reach the model.
			schema, err := connector.QuerySchema(context.Background(), cfg)
			require.NoError(t, err)
			require.Empty(t, schema[0].Metadata["relationships"])
			rel.Description = "Customer owning the order"
			cfg.Settings["relationships"] = []relationship{rel}
			schema, err = connector.QuerySchema(context.Background(), cfg)
			require.NoError(t, err)
			require.Equal(t, []string{"public.orders.customer_id → public.customers.id (Customer owning the order)"}, schema[0].Metadata["relationships"])

			discoveryErr = errors.New("fixture foreign key failure")
			_, err = connector.ListResources(context.Background(), cfg, "")
			require.ErrorContains(t, err, "fixture foreign key failure")
		})
	}
}

func TestReadForeignKeys(t *testing.T) {
	oversized := sqlmock.NewRows([]string{"fs", "ft", "fc", "ts", "tt", "tc"})
	for i := 0; i < 1001; i++ {
		oversized.AddRow("public", "orders", "customer_id", "public", "customers", "id")
	}
	for _, tc := range []struct {
		name string
		rows *sqlmock.Rows
		want string
	}{
		{"valid foreign key", sqlmock.NewRows([]string{"fs", "ft", "fc", "ts", "tt", "tc"}).
			AddRow("public", "orders", "customer_id", "public", "customers", "id"), ""},
		{"scan failure", sqlmock.NewRows([]string{"fs", "ft", "fc", "ts", "tt", "tc"}).AddRow("public", "orders", nil, "public", "customers", "id"), "scan database foreign keys"},
		{"iteration failure", sqlmock.NewRows([]string{"fs", "ft", "fc", "ts", "tt", "tc"}).
			AddRow("public", "orders", "customer_id", "public", "customers", "id").RowError(0, errors.New("fixture read failure")), "fixture read failure"},
		{"discovery bound", oversized, "discovery limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			mock.ExpectQuery("catalog").WillReturnRows(tc.rows)
			rows, err := db.Query("catalog")
			require.NoError(t, err)
			defer rows.Close()
			result, err := readForeignKeys(rows)
			if tc.want == "" {
				require.NoError(t, err)
				require.Equal(t, []relationship{{
					From: columnRef{"public", "orders", "customer_id"},
					To:   columnRef{"public", "customers", "id"},
				}}, result)
			} else {
				require.ErrorContains(t, err, tc.want)
				require.Nil(t, result)
			}
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestRelationshipDescriptionsAndReverseDuplicates(t *testing.T) {
	rel := relationship{From: columnRef{"public", "orders", "customer_id"}, To: columnRef{"public", "customers", "id"}, Description: "Order owner"}
	require.NoError(t, validateRelationships([]relationship{rel}))
	reverse := relationship{From: rel.To, To: rel.From}
	require.ErrorContains(t, validateRelationships([]relationship{rel, reverse}), "duplicate")
	for _, description := range []string{strings.Repeat("x", 1025), "{{instruction}}", string([]byte{0xff})} {
		rel.Description = description
		require.ErrorContains(t, validateRelationships([]relationship{rel}), "description")
	}
}
