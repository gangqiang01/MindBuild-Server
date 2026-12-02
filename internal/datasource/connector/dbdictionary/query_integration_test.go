package dbdictionary

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Tencent/WeKnora/internal/types"
	"github.com/Tencent/WeKnora/internal/utils"
	"github.com/stretchr/testify/require"
)

// WEKNORA_TEST_MARIADB=1 starts an owned container using the cached image.
// The child loads the fixture CA before any process-global system roots are cached.
func TestGuardedQueryMariaDB1011(t *testing.T) {
	if os.Getenv("WEKNORA_TEST_MARIADB") != "1" {
		t.Skip("set WEKNORA_TEST_MARIADB=1 to create an isolated MariaDB 10.11 container")
	}
	if token := os.Getenv("WEKNORA_TEST_MARIADB_CHILD"); token != "" {
		runMariaDBChecks(t, token)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Second)
	defer cancel()
	mariaDocker(t, ctx, "", "image", "inspect", "mariadb:10.11", "--format", "{{.Id}}")
	token := make([]byte, 12)
	_, err := rand.Read(token)
	require.NoError(t, err)
	id := hex.EncodeToString(token)
	name := "weknora-query-test-" + id
	dir, err := filepath.Abs("." + name)
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(dir, 0700))
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	rowIntegrationCertificates(t, dir)
	for _, file := range []string{"ca.crt", "server.crt", "server.key"} {
		// The ephemeral server runs as mysql, not the host test user. The
		// containing directory stays private and only the individual files mount.
		require.NoError(t, os.Chmod(filepath.Join(dir, file), 0644))
	}
	var host string
	for attempt := 0; attempt < 8; attempt++ {
		subnet := fmt.Sprintf("172.31.%d", (int(token[0])+attempt*17)%256)
		cmd := exec.CommandContext(ctx, "docker", "network", "create", "--internal", "--subnet", subnet+".0/24", name)
		output, err := cmd.CombinedOutput()
		if err == nil {
			host = subnet + ".10"
			break
		}
		require.True(t, strings.Contains(string(output), "overlap"), "create test network: %s", output)
	}
	require.NotEmpty(t, host, "no unused private test subnet")
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		mariaDocker(t, cleanup, "", "network", "rm", name)
	})
	mariaDocker(t, ctx, "", "run", "--pull=never", "--detach", "--name", name,
		"--label", "org.weknora.mysql-test="+id, "--network", name, "--ip", host,
		"--mount", "type=tmpfs,destination=/var/lib/mysql",
		"--mount", "type=bind,source="+filepath.Join(dir, "server.crt")+",destination=/server.crt,readonly",
		"--mount", "type=bind,source="+filepath.Join(dir, "server.key")+",destination=/server.key,readonly",
		"--mount", "type=bind,source="+filepath.Join(dir, "ca.crt")+",destination=/ca.crt,readonly",
		"--env", "MARIADB_ROOT_PASSWORD="+id, "mariadb:10.11",
		"--ssl-cert=/server.crt", "--ssl-key=/server.key", "--ssl-ca=/ca.crt",
		"--require-secure-transport=ON", "--skip-name-resolve")
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer cancel()
		mariaDocker(t, cleanup, "", "rm", "--force", "--volumes", name)
	})
	address := net.JoinHostPort(host, "3306")
	deadline := time.Now().Add(45 * time.Second)
	for {
		conn, err := net.DialTimeout("tcp", address, 400*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("owned MariaDB did not start: %v\n%s", err, mariaDocker(t, ctx, "", "logs", name))
		}
		time.Sleep(300 * time.Millisecond)
	}
	executable, err := os.Executable()
	require.NoError(t, err)
	child := exec.CommandContext(ctx, executable, "-test.run=^TestGuardedQueryMariaDB1011$", "-test.v")
	child.Env = append(os.Environ(),
		"WEKNORA_TEST_MARIADB_CHILD="+id,
		"SSL_CERT_FILE="+filepath.Join(dir, "ca.crt"), "SSL_CERT_DIR="+filepath.Join(dir, "no-other-cas"))
	output, err := child.CombinedOutput()
	require.NoError(t, err, "isolated MariaDB checks:\n%s", output)
	t.Logf("%s", output)
}

func mariaDocker(t *testing.T, ctx context.Context, input string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(ctx, "docker", args...)
	if input != "" {
		cmd.Stdin = strings.NewReader(input)
	}
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "docker %s: %s", args[0], output)
	return strings.TrimSpace(string(output))
}

func runMariaDBChecks(t *testing.T, id string) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	raw, err := hex.DecodeString(id)
	require.NoError(t, err)
	require.Len(t, raw, 12)
	name := "weknora-query-test-" + id
	label := mariaDocker(t, ctx, "", "inspect", "--format", `{{index .Config.Labels "org.weknora.mysql-test"}}`, name)
	require.Equal(t, id, label, "never seed a container not owned by the fixture")
	host := mariaDocker(t, ctx, "", "inspect", "--format", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", name)
	address := net.JoinHostPort(host, "3306")
	execSQL := func(query string) string {
		t.Helper()
		return mariaDocker(t, ctx, query, "exec", "-i", "--env", "MYSQL_PWD="+id, name,
			"mariadb", "--user=root", "--batch", "--skip-column-names")
	}
	require.Contains(t, execSQL("SELECT VERSION();"), "10.11.")
	readerPassword := "reader_" + id
	execSQL(fmt.Sprintf(`
CREATE DATABASE fixture;
CREATE TABLE fixture.customers (id bigint PRIMARY KEY, name varchar(100) NOT NULL) ENGINE=InnoDB;
CREATE TABLE fixture.temporal_docs (id bigint PRIMARY KEY, day date, wall datetime(6), instant timestamp(6) NULL, clock time(6), empty_date date);
SET time_zone = '+08:00';
INSERT INTO fixture.temporal_docs VALUES (1, '2026-03-01', '2026-03-01 00:30:45.123', '2026-03-01 00:30:45.123', '23:59:59.12', NULL);
CREATE TABLE fixture.docs (
    id bigint PRIMARY KEY, customer_id bigint NOT NULL, title varchar(100) NOT NULL, body text NOT NULL,
    updated datetime(6) NOT NULL, deleted boolean NOT NULL DEFAULT false, payload blob, hidden varchar(100)
) ENGINE=InnoDB;
INSERT INTO fixture.customers VALUES(10,'Acme');
INSERT INTO fixture.docs VALUES
  (1,10,'One','First','2026-01-01 01:00:00',false, X'deadbeef','private fixture value'),
  (2,10,'Two','Second','2026-01-01 01:00:00',false, NULL,NULL),
  (3,10,'Three','Third','2026-01-01 01:00:00',false, NULL,NULL);
CREATE TABLE fixture.ai_backing (id bigint PRIMARY KEY, label varchar(100), hidden varchar(100)) ENGINE=InnoDB;
INSERT INTO fixture.ai_backing VALUES (7,'Public summary','private fixture value');
CREATE SQL SECURITY DEFINER VIEW fixture.ai_summary AS SELECT id,label FROM fixture.ai_backing;
CREATE USER 'fixture_reader'@'%%' IDENTIFIED BY '%s' REQUIRE SSL;
GRANT SELECT (id,name) ON fixture.customers TO 'fixture_reader'@'%%';
GRANT SELECT ON fixture.temporal_docs TO 'fixture_reader'@'%%';
GRANT SELECT (id,label) ON fixture.ai_summary TO 'fixture_reader'@'%%';
GRANT SELECT (id,customer_id,title,body,updated,deleted,payload,hidden) ON fixture.docs TO 'fixture_reader'@'%%';`, readerPassword))

	c := NewMySQLDatabaseConnector()
	utils.SetSSRFWhitelistFromRaw(strings.Split(address, ":")[0])
	docs := c.resourcePrefix + "fixture.docs"
	customers := c.resourcePrefix + "fixture.customers"
	connectionHost, connectionPort, err := net.SplitHostPort(address)
	require.NoError(t, err)
	config := func(resources []string, mapping *RowMapping) *types.DataSourceConfig {
		cfg := &types.DataSourceConfig{Type: c.Type(), ResourceIDs: resources, Credentials: map[string]any{
			"host": connectionHost, "port": connectionPort, "database": "fixture",
			"username": "fixture_reader", "password": readerPassword, "ssl": "true",
		}}
		if mapping != nil {
			b, err := json.Marshal(map[string]any{"mappings": []RowMapping{*mapping}, "page_size": 1})
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(b, &cfg.Settings))
		}
		return cfg
	}
	queryCfg := config([]string{docs, customers}, nil)
	temporal := RowMapping{ResourceID: c.resourcePrefix + "fixture.temporal_docs", PrimaryKey: "id",
		TitleTemplate: "{{.id}}", BodyTemplate: "{{.day}}|{{.wall}}|{{.instant}}|{{.clock}}|{{.empty_date}}"}
	temporalCfg := config([]string{temporal.ResourceID}, &temporal)
	temporalItems, err := c.FetchAll(ctx, temporalCfg, temporalCfg.ResourceIDs)
	require.NoError(t, err)
	require.Len(t, temporalItems, 1)
	require.Equal(t, "2026-03-01|2026-03-01T00:30:45.123|2026-02-28T16:30:45.123Z|23:59:59.120000|", string(temporalItems[0].Content))
	// Plain SELECTs over the introspected tables work; the parser still
	// rejects anything outside the read-only SELECT subset.
	result, err := c.Query(ctx, queryCfg, `SELECT id FROM fixture.docs ORDER BY id LIMIT 3`)
	require.NoError(t, err)
	require.Equal(t, []string{"id"}, result.Columns)
	require.Len(t, result.Rows, 3)
	require.Contains(t, result.SQL, "LIMIT 3")
	// Blob columns are omitted from query discovery and rejected before planning.
	_, err = c.Query(ctx, queryCfg, "SELECT payload FROM docs")
	require.EqualError(t, err, "column_not_allowed")
	// Write/export statements never pass the SELECT-only parser.
	_, err = c.Query(ctx, queryCfg, "SELECT id FROM docs INTO OUTFILE '/forbidden-export'")
	require.ErrorAs(t, err, new(*QueryError))
	_, err = c.Query(ctx, queryCfg, "DELETE FROM fixture.docs")
	require.ErrorAs(t, err, new(*QueryError))

	mapping := RowMapping{ResourceID: docs, PrimaryKey: "id", UpdatedAt: "updated", DeletedColumn: "deleted",
		TitleTemplate: "{{.title}}", BodyTemplate: "{{.body}}", MetadataColumns: []string{"id"}}
	rowsCfg := config([]string{docs}, &mapping)
	binaryMapping := mapping
	binaryMapping.BodyTemplate = "{{.payload}}"
	_, err = c.FetchAll(ctx, config([]string{docs}, &binaryMapping), []string{docs})
	require.ErrorContains(t, err, `column "payload" has unsupported type "blob"`)
	items, cursor, err := c.FetchAllFromCursor(ctx, rowsCfg, []string{docs}, nil)
	require.NoError(t, err)
	require.Len(t, items, 3, "equal timestamps must paginate by key")
	ids := map[string]string{}
	for _, item := range items {
		ids[item.Metadata["id"]] = item.ExternalID
	}
	items, cursor, err = c.FetchIncremental(ctx, rowsCfg, cursor)
	require.NoError(t, err)
	require.Empty(t, items)
	execSQL(`UPDATE fixture.docs SET updated='2026-01-01 02:00:00' WHERE id=1;`)
	items, cursor, err = c.FetchIncremental(ctx, rowsCfg, cursor)
	require.NoError(t, err)
	require.Empty(t, items, "timestamp only does not change content hash")
	execSQL(`UPDATE fixture.docs SET body='Changed text',updated='2026-01-01 03:00:00' WHERE id=1;
UPDATE fixture.docs SET deleted=true,updated='2026-01-01 03:00:00' WHERE id=2;`)
	items, cursor, err = c.FetchIncremental(ctx, rowsCfg, cursor)
	require.NoError(t, err)
	require.Len(t, items, 2)
	require.Equal(t, ids["1"], items[0].ExternalID)
	require.Contains(t, string(items[0].Content), "Changed text")
	require.Equal(t, ids["2"], items[1].ExternalID)
	require.True(t, items[1].IsDeleted)
	execSQL(`DELETE FROM fixture.docs WHERE id=3;`)
	state, err := rowState(cursor)
	require.NoError(t, err)
	state.Reconciled = time.Now().Add(-25 * time.Hour)
	items, _, err = c.FetchIncremental(ctx, rowsCfg, rowCursor(state, cursor.LastSyncTime))
	require.NoError(t, err)
	deletedIDs := map[string]bool{}
	for _, item := range items {
		require.True(t, item.IsDeleted)
		deletedIDs[item.ExternalID] = true
	}
	require.True(t, deletedIDs[ids["3"]], "full reconciliation detects physical deletion")
	preview, err := c.PreviewRows(ctx, rowsCfg)
	require.NoError(t, err)
	require.Len(t, preview.Items, 2)
	require.False(t, preview.Truncated)

	// A granted view is discovered like any other table; its ungranted base
	// table stays invisible to introspection and out of the query scope.
	// MariaDB needs SHOW VIEW plus SELECT on the backing projection before
	// EXPLAIN (mandatory in the query path) can plan through the view.
	execSQL(`GRANT SHOW VIEW ON fixture.ai_summary TO 'fixture_reader'@'%';`)
	execSQL(`GRANT SELECT (id,label) ON fixture.ai_backing TO 'fixture_reader'@'%';`)
	viewCfg := config([]string{c.resourcePrefix + "fixture.ai_summary"}, nil)
	result, err = c.Query(ctx, viewCfg, "SELECT * FROM fixture.ai_summary ORDER BY id")
	require.NoError(t, err)
	require.Equal(t, []string{"id", "label"}, result.Columns)
	require.Equal(t, [][]any{{"7", "Public summary"}}, result.Rows)
	_, err = c.Query(ctx, viewCfg, "SELECT id FROM fixture.ai_backing")
	require.EqualError(t, err, "table_not_allowed")
	_, err = c.Query(ctx, queryCfg, "SELECT id FROM fixture.ai_summary")
	require.EqualError(t, err, "table_not_allowed")

	// Granting UPDATE does not widen the connector: every session opens a
	// read-only transaction, so row sync keeps working without grant gates.
	execSQL(`GRANT UPDATE (body) ON fixture.docs TO 'fixture_reader'@'%';`)
	items, _, err = c.FetchIncremental(ctx, rowsCfg, cursor)
	require.NoError(t, err)
	require.Empty(t, items)
}
