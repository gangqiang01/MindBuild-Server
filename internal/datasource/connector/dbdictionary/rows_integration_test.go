package dbdictionary

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/utils"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
)

const rowPG14Bin = "/usr/lib/postgresql/14/bin"

// Opt in with WEKNORA_TEST_ROWS_PG14=1. This test owns its cluster and never
// accepts a service address from the environment.
func TestRowPostgres14Integration(t *testing.T) {
	if os.Getenv("WEKNORA_TEST_ROWS_PG14_CHILD") == "1" {
		runRowPostgres14Checks(t)
		return
	}
	if os.Getenv("WEKNORA_TEST_ROWS_PG14") != "1" {
		t.Skip("set WEKNORA_TEST_ROWS_PG14=1 to create an isolated PostgreSQL 14 cluster")
	}
	require.NotEqual(t, 0, os.Geteuid(), "initdb requires a non-root test process")
	for _, binary := range []string{"initdb", "pg_ctl", "postgres"} {
		_, err := os.Stat(filepath.Join(rowPG14Bin, binary))
		require.NoError(t, err)
	}
	host := rowIntegrationPrivateIP(t)
	listener, err := net.Listen("tcp4", net.JoinHostPort(host, "0"))
	require.NoError(t, err)
	port := listener.Addr().(*net.TCPAddr).Port
	require.NoError(t, listener.Close())
	dir, err := os.MkdirTemp(".", ".rows-pg14-")
	require.NoError(t, err)
	dir, err = filepath.Abs(dir)
	require.NoError(t, err)
	data := filepath.Join(dir, "data")
	logPath := filepath.Join(dir, "server.log")
	started := false
	t.Cleanup(func() {
		if started {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			output, err := exec.CommandContext(ctx, filepath.Join(rowPG14Bin, "pg_ctl"),
				"-D", data, "-m", "fast", "-w", "stop").CombinedOutput()
			if err != nil {
				t.Errorf("stop owned PostgreSQL cluster: %v: %s", err, output)
				return
			}
		}
		require.NoError(t, os.RemoveAll(dir))
	})
	run := func(binary string, args ...string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		output, err := exec.CommandContext(ctx, filepath.Join(rowPG14Bin, binary), args...).CombinedOutput()
		require.NoError(t, err, "%s: %s", binary, output)
	}
	run("initdb", "-D", data, "-U", "rows_admin", "--auth-local=trust", "--auth-host=reject", "--no-locale", "--encoding=UTF8")
	rowIntegrationCertificates(t, dir)
	conf := fmt.Sprintf(`
listen_addresses = '%s'
port = %d
unix_socket_directories = ''
ssl = on
ssl_cert_file = '%s/server.crt'
ssl_key_file = '%s/server.key'
password_encryption = 'scram-sha-256'
log_statement = 'all'
logging_collector = off
fsync = off
`, host, port, dir, dir)
	file, err := os.OpenFile(filepath.Join(data, "postgresql.conf"), os.O_APPEND|os.O_WRONLY, 0600)
	require.NoError(t, err)
	_, err = file.WriteString(conf)
	require.NoError(t, err)
	require.NoError(t, file.Close())
	hba := fmt.Sprintf("hostssl all rows_admin %s/32 trust\nhostssl all rows_reader %s/32 scram-sha-256\nhost all all 0.0.0.0/0 reject\nhost all all ::0/0 reject\n", host, host)
	require.NoError(t, os.WriteFile(filepath.Join(data, "pg_hba.conf"), []byte(hba), 0600))
	started = true
	run("pg_ctl", "-D", data, "-l", logPath, "-w", "start")
	// A fresh test process loads only this fixture CA into its system-root
	// lookup. This avoids dependence on crypto/x509's process-global root cache.
	executable, err := os.Executable()
	require.NoError(t, err)
	childCtx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	command := exec.CommandContext(childCtx, executable, "-test.run=^TestRowPostgres14Integration$", "-test.v")
	command.Env = append(os.Environ(),
		"WEKNORA_TEST_ROWS_PG14_CHILD=1",
		"WEKNORA_TEST_ROWS_PG14_ADDRESS="+net.JoinHostPort(host, strconv.Itoa(port)),
		"WEKNORA_TEST_ROWS_PG14_DIR="+dir,
		"SSL_CERT_FILE="+filepath.Join(dir, "ca.crt"),
		"SSL_CERT_DIR="+filepath.Join(dir, "unused-cert-directory"))
	output, err := command.CombinedOutput()
	if err != nil {
		logged, readErr := os.ReadFile(logPath)
		if readErr == nil {
			for _, line := range strings.Split(string(logged), "\n") {
				if strings.Contains(line, "ERROR:") {
					t.Log(line)
				}
			}
		}
	}
	require.NoError(t, err, "isolated PostgreSQL checks:\n%s", output)
	t.Logf("%s", output)
}

func rowIntegrationPrivateIP(t *testing.T) string {
	t.Helper()
	addresses, err := net.InterfaceAddrs()
	require.NoError(t, err)
	for _, address := range addresses {
		ip, _, err := net.ParseCIDR(address.String())
		if err == nil && ip.To4() != nil && ip.IsPrivate() && !ip.IsLoopback() {
			return ip.String()
		}
	}
	t.Fatal("an RFC1918 interface is required by the connector's endpoint policy")
	return ""
}

func rowIntegrationCertificates(t *testing.T, dir string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	now := time.Now()
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "isolated rows test CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	require.NoError(t, err)
	serverKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	server := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "rows.test"},
		DNSNames: []string{"rows.test"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	serverDER, err := x509.CreateCertificate(rand.Reader, server, ca, &serverKey.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(serverKey)
	require.NoError(t, err)
	for name, block := range map[string]*pem.Block{
		"ca.crt": {Type: "CERTIFICATE", Bytes: caDER}, "server.crt": {Type: "CERTIFICATE", Bytes: serverDER},
		"server.key": {Type: "PRIVATE KEY", Bytes: keyDER},
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), pem.EncodeToMemory(block), 0600))
	}
}

func runRowPostgres14Checks(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	dir, address := os.Getenv("WEKNORA_TEST_ROWS_PG14_DIR"), os.Getenv("WEKNORA_TEST_ROWS_PG14_ADDRESS")
	require.NotEmpty(t, dir)
	require.NotEmpty(t, address)
	host, portText, err := net.SplitHostPort(address)
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)
	cfg, err := pgx.ParseConfig("host=localhost user=rows_admin dbname=postgres sslmode=verify-full")
	require.NoError(t, err)
	cfg.Host, cfg.Port = host, uint16(port)
	cfg.TLSConfig.ServerName = "rows.test"
	cfg.Fallbacks = nil
	admin, err := pgx.ConnectConfig(ctx, cfg)
	require.NoError(t, err)
	defer closeConnection(admin)
	var actualData string
	require.NoError(t, admin.QueryRow(ctx, "SHOW data_directory").Scan(&actualData))
	require.Equal(t, filepath.Join(dir, "data"), actualData, "never seed an unrelated database")
	execSQL := func(query string) {
		t.Helper()
		_, err := admin.Exec(ctx, query)
		require.NoError(t, err)
	}
	execSQL(`REVOKE CREATE ON SCHEMA public FROM PUBLIC;
REVOKE TEMPORARY ON DATABASE postgres FROM PUBLIC;
CREATE ROLE rows_reader LOGIN PASSWORD 'isolated-test-only' NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS;
CREATE TABLE public.docs (id bigint PRIMARY KEY, title text NOT NULL, body text NOT NULL,
updated timestamp with time zone NOT NULL, deleted boolean NOT NULL DEFAULT false, payload bytea, internal_note text);
CREATE TABLE public.other_docs (id bigint PRIMARY KEY, title text NOT NULL);
CREATE TABLE public.temporal_docs (id bigint PRIMARY KEY, day date, wall timestamp without time zone, instant timestamptz, clock time, empty_date date, updated timestamptz NOT NULL);
INSERT INTO public.temporal_docs VALUES (1, '2026-03-01', '2026-03-01 00:30:45.123', '2026-03-01 00:30:45.123+08', '23:59:59.12', NULL, '2026-03-02 00:00:00+00');
INSERT INTO public.docs (id,title,body,updated,payload)
SELECT i,'Title '||i,'Body '||i,'2026-01-01 00:00:00+00'::timestamptz,decode('deadbeef','hex') FROM generate_series(1,12) i;
INSERT INTO public.other_docs VALUES (1,'Outside selected scope');
GRANT USAGE ON SCHEMA public TO rows_reader;
GRANT SELECT (id,title,body,updated,deleted,payload) ON public.docs TO rows_reader;
GRANT SELECT ON public.other_docs, public.temporal_docs TO rows_reader;`)
	c := NewPostgresDatabaseConnector()
	utils.SetSSRFWhitelistFromRaw(host)
	t.Cleanup(func() { utils.SetSSRFWhitelistFromRaw("") })
	target := endpoint{Address: address, TLS: true, Database: "postgres", Username: "rows_reader"}
	mapping := testRowMapping()
	mapping.TitleTemplate = "{{.title}}"
	config := rowTestConfig(t, mapping)
	config.Credentials = map[string]interface{}{
		"host": host, "port": portText, "database": "postgres",
		"username": "rows_reader", "password": "isolated-test-only", "ssl": "true",
	}
	config.Settings["page_size"] = 2

	t.Run("query catalog supports attributes with and without generated metadata", func(t *testing.T) {
		execSQL(`CREATE TABLE public.query_catalog_compat (
id bigint, title text, computed bigint GENERATED ALWAYS AS (id + 1) STORED, payload bytea);
GRANT SELECT ON public.query_catalog_compat TO rows_reader;`)
		connCfg, err := postgresConfig(target, "isolated-test-only")
		require.NoError(t, err)
		conn, err := pgx.ConnectConfig(ctx, connCfg)
		require.NoError(t, err)
		defer closeConnection(conn)
		for _, legacy := range []bool{false, true} {
			query := postgresQueryColumns
			if legacy {
				// Emulate the pre-12 pg_attribute row shape on the owned test server.
				query = strings.Replace(query, "JOIN pg_catalog.pg_attribute a",
					"JOIN (SELECT attrelid, attname, atttypid, attnum, attisdropped FROM pg_catalog.pg_attribute) a", 1)
			}
			rows, err := conn.Query(ctx, query, "public", "query_catalog_compat")
			require.NoError(t, err)
			columns, err := readQueryColumns(rows, false)
			rows.Close()
			require.NoError(t, err)
			expected := []column{{Name: "id", Type: "int8"}, {Name: "title", Type: "text"}}
			if legacy {
				expected = append(expected, column{Name: "computed", Type: "int8"})
			}
			require.ElementsMatch(t, expected, columns)
		}
	})

	t.Run("date time and timestamps render by database type", func(t *testing.T) {
		m := RowMapping{ResourceID: "pgrow:public.temporal_docs", PrimaryKey: "id", UpdatedAt: "updated", TitleTemplate: "{{.id}}",
			BodyTemplate: "{{.day}}|{{.wall}}|{{.instant}}|{{.clock}}|{{.empty_date}}"}
		cfg := rowTestConfig(t, m)
		cfg.Credentials = config.Credentials
		items, cursor, err := c.FetchAllFromCursor(ctx, cfg, cfg.ResourceIDs, nil)
		require.NoError(t, err)
		require.Len(t, items, 1)
		require.Equal(t, "2026-03-01|2026-03-01T00:30:45.123|2026-02-28T16:30:45.123Z|23:59:59.12|", string(items[0].Content))
		state, err := rowState(cursor)
		require.NoError(t, err)
		state.ConfigHash = "old-rendering"
		state.Watermarks[m.ResourceID] = state.Watermarks[m.ResourceID].Add(24 * time.Hour)
		for id, record := range state.Records {
			record.Hash = "old-content"
			state.Records[id] = record
		}
		items, _, err = c.FetchIncremental(ctx, cfg, rowCursor(state, time.Now().UTC()))
		require.NoError(t, err)
		require.Len(t, items, 1, "render version change must scan rows below the previous watermark")
	})

	t.Run("mapping validation ignores an unselected binary column", func(t *testing.T) {
		require.NoError(t, c.Validate(ctx, config))
		binaryMapping := mapping
		binaryMapping.BodyTemplate = "{{.payload}}"
		binaryConfig := rowTestConfig(t, binaryMapping)
		binaryConfig.Credentials = config.Credentials
		require.ErrorContains(t, c.Validate(ctx, binaryConfig), `column "payload" has unsupported type "bytea"`)
	})

	t.Run("approved physical query is explained and limited", func(t *testing.T) {
		logPath := filepath.Join(dir, "server.log")
		before, err := os.ReadFile(logPath)
		require.NoError(t, err)
		result, err := c.Query(ctx, config, `SELECT id, title FROM public.docs ORDER BY id LIMIT 3`)
		require.NoError(t, err)
		require.Equal(t, []string{"id", "title"}, result.Columns)
		require.Len(t, result.Rows, 3)
		require.Equal(t, "Title 1", result.Rows[0][1])
		require.Equal(t, "Title 3", result.Rows[2][1])
		require.Equal(t, []string{"public.docs"}, result.Scope)
		require.Contains(t, result.SQL, "LIMIT 3")
		after, err := os.ReadFile(logPath)
		require.NoError(t, err)
		logged := string(after[len(before):])
		require.Contains(t, logged, "EXPLAIN (FORMAT JSON) "+result.SQL)
		require.Contains(t, logged, "SET LOCAL statement_timeout")
		require.Contains(t, result.SQL, `ONLY "public"."docs"`)
	})

	t.Run("query denies forbidden column and unselected approved table", func(t *testing.T) {
		// Introspection (a catalog read) happens before statement parsing, so
		// a denial guarantees no EXPLAIN/business query, only catalog access.
		logPath := filepath.Join(dir, "server.log")
		before, err := os.ReadFile(logPath)
		require.NoError(t, err)
		result, err := c.Query(ctx, config, `SELECT internal_note FROM public.docs LIMIT 1`)
		require.ErrorContains(t, err, "column_not_allowed")
		require.Nil(t, result)
		result, err = c.Query(ctx, config, `SELECT id, title FROM public.other_docs LIMIT 1`)
		require.ErrorContains(t, err, "table_not_allowed")
		require.Nil(t, result)
		after, err := os.ReadFile(logPath)
		require.NoError(t, err)
		logged := string(after[len(before):])
		require.NotContains(t, logged, "EXPLAIN")
		require.NotContains(t, logged, `FROM "public"."docs"`)
	})

	t.Run("approved DBA view exposes only its projection", func(t *testing.T) {
		execSQL(`CREATE SCHEMA ai;
CREATE TABLE public.ticket_source (id bigint PRIMARY KEY, title text NOT NULL, internal_note text NOT NULL);
INSERT INTO public.ticket_source VALUES (1,'Fixture ticket','Not exposed');
CREATE VIEW ai.ticket_view AS SELECT id, title FROM public.ticket_source;
GRANT USAGE ON SCHEMA ai TO rows_reader;
GRANT SELECT ON ai.ticket_view TO rows_reader;`)
		var canReadBase bool
		require.NoError(t, admin.QueryRow(ctx, `SELECT has_any_column_privilege('rows_reader','public.ticket_source','SELECT')`).Scan(&canReadBase))
		require.False(t, canReadBase)

		viewConfig := *config
		viewConfig.Settings = nil
		viewConfig.ResourceIDs = []string{"pgrow:ai.ticket_view"}

		result, err := c.Query(ctx, &viewConfig, `SELECT id, title FROM ai.ticket_view LIMIT 1`)
		require.NoError(t, err)
		require.Equal(t, []string{"id", "title"}, result.Columns)
		require.Equal(t, []string{"ai.ticket_view"}, result.Scope)
		require.Len(t, result.Rows, 1)
		require.Equal(t, "Fixture ticket", result.Rows[0][1])

		result, err = c.Query(ctx, &viewConfig, `SELECT internal_note FROM ai.ticket_view LIMIT 1`)
		require.ErrorContains(t, err, "column_not_allowed")
		require.Nil(t, result)
		result, err = c.Query(ctx, &viewConfig, `SELECT id, title FROM public.ticket_source LIMIT 1`)
		require.ErrorContains(t, err, "table_not_allowed")
		require.Nil(t, result)
	})

	t.Run("read-only transaction blocks every write", func(t *testing.T) {
		// Account grant checks are intentionally gone: write protection is
		// enforced by the read-only transaction itself, even when the
		// database role happens to hold UPDATE.
		db, tx, err := c.openReadOnly(ctx, target, "isolated-test-only")
		require.NoError(t, err)
		_, err = tx.ExecContext(ctx, `INSERT INTO public.docs(id,title,body,updated) VALUES(99,'denied','denied',now())`)
		require.Error(t, err)
		require.NoError(t, tx.Rollback())
		require.NoError(t, db.Close())
		execSQL(`GRANT UPDATE(body) ON public.docs TO rows_reader`)
		db, tx, err = c.openReadOnly(ctx, target, "isolated-test-only")
		require.NoError(t, err)
		_, err = tx.ExecContext(ctx, `UPDATE public.docs SET body='denied' WHERE id=1`)
		require.Error(t, err)
		require.NoError(t, tx.Rollback())
		require.NoError(t, db.Close())
		execSQL(`REVOKE UPDATE(body) ON public.docs FROM rows_reader`)
	})

	t.Run("binary rejected before business SELECT", func(t *testing.T) {
		logPath := filepath.Join(dir, "server.log")
		before, err := os.ReadFile(logPath)
		require.NoError(t, err)
		binaryMapping := mapping
		binaryMapping.BodyTemplate = "{{.payload}}"
		binaryConfig := rowTestConfig(t, binaryMapping)
		binaryConfig.Credentials = map[string]any{
			"host": host, "port": portText, "database": "postgres",
			"username": "rows_reader", "password": "isolated-test-only", "ssl": "true",
		}
		items, next, err := c.fetchRows(ctx, binaryConfig, nil, true)
		require.ErrorContains(t, err, `column "payload" has unsupported type "bytea"`)
		require.Nil(t, items)
		require.Nil(t, next)
		after, err := os.ReadFile(logPath)
		require.NoError(t, err)
		logged := string(after[len(before):])
		require.Contains(t, logged, "pg_catalog.pg_attribute")
		require.NotContains(t, logged, `FROM "public"."docs"`, "no business row can be read before type validation")
	})

	items, cursor, err := c.fetchRows(ctx, config, nil, true)
	require.NoError(t, err)
	require.Len(t, items, 12, "equal timestamps must paginate by PK without skipping rows")
	byKey := map[string]string{}
	for _, item := range items {
		byKey[item.Metadata["id"]] = item.ExternalID
		require.NotEmpty(t, item.Content)
		require.False(t, item.IsDeleted)
	}
	require.Len(t, byKey, 12)
	items, cursor, err = c.fetchRows(ctx, config, cursor, false)
	require.NoError(t, err)
	require.Empty(t, items, "hashes should skip unchanged rows at the replayed timestamp boundary")
	execSQL(`UPDATE public.docs SET updated=updated+interval '1 hour' WHERE id=1`)
	items, cursor, err = c.fetchRows(ctx, config, cursor, false)
	require.NoError(t, err)
	require.Empty(t, items, "timestamp-only changes should not reingest a document")
	execSQL(`UPDATE public.docs SET body='Changed body',updated='2026-01-01 02:00:00+00' WHERE id=1`)
	items, cursor, err = c.fetchRows(ctx, config, cursor, false)
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.Equal(t, byKey["1"], items[0].ExternalID)
	require.Contains(t, string(items[0].Content), "Changed body")
	execSQL(`UPDATE public.docs SET deleted=true,updated='2026-01-01 03:00:00+00' WHERE id=2`)
	items, cursor, err = c.fetchRows(ctx, config, cursor, false)
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.Equal(t, byKey["2"], items[0].ExternalID)
	require.True(t, items[0].IsDeleted)
	execSQL(`DELETE FROM public.docs WHERE id=3`)
	state, err := rowState(cursor)
	require.NoError(t, err)
	state.Reconciled = time.Now().Add(-25 * time.Hour)
	cursor = rowCursor(state, cursor.LastSyncTime)
	items, cursor, err = c.fetchRows(ctx, config, cursor, false)
	require.NoError(t, err)
	foundPhysicalDeletion := false
	for _, item := range items {
		if item.ExternalID == byKey["3"] && item.IsDeleted {
			foundPhysicalDeletion = true
		}
	}
	require.True(t, foundPhysicalDeletion, "periodic reconciliation must emit physical deletion")
	state, err = rowState(cursor)
	require.NoError(t, err)
	require.NotContains(t, state.Records, byKey["2"])
	require.NotContains(t, state.Records, byKey["3"])
	require.Len(t, state.Records, 10)
	preview, err := c.PreviewRows(ctx, config)
	require.NoError(t, err)
	require.Len(t, preview.Items, 11)
	require.False(t, preview.Truncated)
	require.Equal(t, "Title 1", preview.Items[0].Title)

	t.Run("no timestamp performs full hash scans", func(t *testing.T) {
		withoutTimestamp := mapping
		withoutTimestamp.UpdatedAt = ""
		noTimeConfig := rowTestConfig(t, withoutTimestamp)
		noTimeConfig.Credentials = map[string]any{
			"host": host, "port": portText, "database": "postgres",
			"username": "rows_reader", "password": "isolated-test-only", "ssl": "true",
		}
		noTimeConfig.Settings["page_size"] = 2
		_, baseline, err := c.fetchRows(ctx, noTimeConfig, nil, true)
		require.NoError(t, err)
		execSQL(`UPDATE public.docs SET body='Changed without timestamp' WHERE id=4`)
		changed, _, err := c.fetchRows(ctx, noTimeConfig, baseline, false)
		require.NoError(t, err)
		found := false
		for _, item := range changed {
			if item.ExternalID == byKey["4"] && strings.Contains(string(item.Content), "Changed without timestamp") {
				found = true
			}
		}
		require.True(t, found)
	})

	t.Run("stream persists pending identities before failed emit", func(t *testing.T) {
		failing := &rowIntegrationHandler{failAt: 2}
		_, err := c.fetchRowStream(ctx, config, nil, true, failing)
		require.ErrorContains(t, err, "intentional integration emit failure")
		require.NotNil(t, failing.cursor)
		pending, err := rowState(failing.cursor)
		require.NoError(t, err)
		require.Zero(t, pending.ConfigHash)
		require.True(t, pending.Reconciled.IsZero())
		require.Len(t, pending.Records, 10)
		resumed := &rowIntegrationHandler{}
		final, err := c.fetchRowStream(ctx, config, failing.cursor, false, resumed)
		require.NoError(t, err)
		require.NotNil(t, final)
		require.Len(t, resumed.items, 11)
		state, err := rowState(final)
		require.NoError(t, err)
		require.NotEmpty(t, state.ConfigHash)
		require.False(t, state.Reconciled.IsZero())
		require.Len(t, state.Records, 10)
	})

	t.Run("preview returns first twenty and flags only additional rows", func(t *testing.T) {
		execSQL(`INSERT INTO public.docs (id,title,body,updated)
SELECT i,'Title '||i,'Body '||i,now() FROM generate_series(13,21) i`)
		preview, err := c.PreviewRows(ctx, config)
		require.NoError(t, err)
		require.Len(t, preview.Items, 20)
		require.False(t, preview.Truncated)
		require.Equal(t, "Title 21", preview.Items[19].Title)

		execSQL(`INSERT INTO public.docs (id,title,body,updated) VALUES (22,'Title 22','Body 22',now())`)
		overflow, err := c.PreviewRows(ctx, config)
		require.NoError(t, err)
		require.True(t, overflow.Truncated)
		require.Equal(t, preview.Items, overflow.Items)
	})
}

type rowIntegrationHandler struct {
	items  []types.FetchedItem
	cursor *types.SyncCursor
	failAt int
}

func (h *rowIntegrationHandler) Emit(_ context.Context, item types.FetchedItem) error {
	if h.failAt != 0 && len(h.items)+1 == h.failAt {
		return errors.New("intentional integration emit failure")
	}
	h.items = append(h.items, item)
	return nil
}

func (h *rowIntegrationHandler) Checkpoint(_ context.Context, cursor *types.SyncCursor) error {
	raw, err := json.Marshal(cursor)
	if err != nil {
		return err
	}
	h.cursor = new(types.SyncCursor)
	return json.Unmarshal(raw, h.cursor)
}
