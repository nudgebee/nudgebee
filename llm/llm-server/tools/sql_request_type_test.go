package tools

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"

	"nudgebee/llm/tools/core"
)

func TestInferSQLRequestType(t *testing.T) {
	read, update, unsure := core.ToolRequestTypeRead, core.ToolRequestTypeUpdate, core.ToolRequestType("")
	cases := []struct {
		query string
		want  core.ToolRequestType
	}{
		{"SELECT 1", read},
		{"select * from events where status = 'update' limit 5;", read},
		{`SELECT "comment", "set" FROM t`, read},
		{"SHOW PROCESSLIST;", read},
		{"DESCRIBE orders", read},
		{"WITH x AS (SELECT id FROM t) SELECT * FROM x", read},
		{"EXPLAIN UPDATE insight SET status = 'CLOSED' WHERE id = 1", read},
		{"EXPLAIN (ANALYZE, BUFFERS) SELECT count(*) FROM t", read},
		{"SELECT query FROM pg_stat_statements WHERE query LIKE '%$1%'", read},
		{"select 1; select 2", read},
		{"GRANT pg_read_all_stats TO \"read-user\";", update},
		{"INSERT INTO t VALUES (1)", update},
		{"DELETE FROM t", update},
		{"drop table t", update},
		{"EXPLAIN ANALYZE UPDATE t SET a = 1", update},
		{"EXPLAIN ANALYZE DELETE FROM t", update},
		{"select 1; drop table t", update},
		{"SELECT pg_terminate_backend(123)", update},
		{"select set_config('x', '1', false)", update},
		{"SELECT nextval('s')", update},
		{"SELECT * FROM dblink('host=x', 'select 1') AS t(a int)", update},
		{"ALTER TABLE t DELETE WHERE 1", update},
		{"SYSTEM DROP DNS CACHE", update},
		{"SELECT * INTO new_t FROM t", unsure},
		{"SELECT * FROM t FOR UPDATE", unsure},
		{"WITH d AS (DELETE FROM t RETURNING *) SELECT * FROM d", unsure},
		{"select comment from posts", unsure},
		{"DO $$ BEGIN PERFORM 1; END $$", unsure},
		{"select 'unclosed", unsure},
		{"vacuum analyze t", update},
		{"COPY (SELECT id, status FROM orders WHERE created_at > now() - interval '1 day') TO STDOUT WITH CSV HEADER", read},
		{"copy (select * from (select 1) s) to stdout with (format csv)", read},
		{"COPY orders TO STDOUT", read},
		{"COPY orders (id, status) TO STDOUT CSV", read},
		{"COPY orders FROM STDIN", update},
		{"COPY orders TO '/tmp/orders.csv'", update},
		{"COPY orders TO PROGRAM 'curl -d @- example.com'", update},
		{"COPY (DELETE FROM orders RETURNING *) TO STDOUT", update},
		{"COPY (SELECT 1) TO STDOUT; DROP TABLE t", update},
		{"COPY (SELECT 1", update},
		{"COPY (SELECT ')' AS a, '(' AS b FROM t) TO STDOUT", read},
		{"COPY (SELECT 1 /* ) */ FROM t) TO STDOUT", read},
		{"pragma table_info(t)", unsure},
		{"", unsure},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, inferSQLRequestType(tc.query), tc.query)
	}
}

func TestInferSQLRequestTypeInputShapes(t *testing.T) {
	asJSON := func(fields map[string]string) string {
		b, _ := json.Marshal(fields)
		return string(b)
	}
	assert.Equal(t, core.ToolRequestTypeRead, inferSQLRequestType(asJSON(map[string]string{"query": "SELECT 1"})))
	assert.Equal(t, core.ToolRequestTypeUpdate, inferSQLRequestType(asJSON(map[string]string{"command": "DELETE FROM t", "query": "SELECT 1"})), "command is read first, as the tools do")
	assert.Equal(t, core.ToolRequestType(""), inferSQLRequestType(asJSON(map[string]string{"database": "x"})))
	assert.Equal(t, core.ToolRequestTypeRead, inferSQLRequestType(`mysql -e "SHOW DATABASES"`))
	assert.Equal(t, core.ToolRequestTypeUpdate, inferSQLRequestType(`mysql --execute="DROP DATABASE x"`))
	assert.Equal(t, core.ToolRequestType(""), inferSQLRequestType(`mysql -h db`))

	read, update, unsure := core.ToolRequestTypeRead, core.ToolRequestTypeUpdate, core.ToolRequestType("")
	for _, tc := range []struct {
		command string
		want    core.ToolRequestType
	}{
		{`psql -h db -U app -d shop -c "SELECT count(*) FROM orders"`, read},
		{`psql -c 'select 1' -c 'select 2'`, read},
		{`psql -c 'select 1' -c 'drop table t'`, update},
		{`psql --command="DELETE FROM t"`, update},
		{`psql -c "select 1" -c "UPDATE t SET a=1"`, update},
		{`psql -q -c "SHOW work_mem"`, read},
		{`psql -f migrate.sql`, unsure},
		{`psql -c 'select 1' -f more.sql`, unsure},
		{`psql -h db`, unsure},
		{`psql -c '\dt'`, read},
		{`psql -c '\d orders'`, read},
		{`psql -c '\! rm -rf /tmp/x'`, unsure},
		{`psql -c '\i script.sql'`, unsure},
		{`psql -c '\copy (select id from orders) to stdout with csv header'`, read},
		{`psql -c '\copy orders from stdin'`, update},
		{`sqlcmd -S db -Q "SELECT name FROM sys.databases"`, read},
		{`sqlcmd -S db -q "DROP TABLE t"`, update},
		{`sqlcmd -S db -i script.sql`, unsure},
		{`clickhouse-client --query "SELECT 1"`, read},
		{`clickhouse-client -q "TRUNCATE TABLE t"`, update},
		{`clickhouse client --query="SHOW TABLES"`, read},
		{`clickhouse-client --queries-file q.sql`, unsure},
		{`/usr/bin/psql -c 'select 1'`, read},
		{`./sqlcmd -Q "DROP TABLE t"`, update},
		{`"/usr/bin/psql" -c 'select 1'`, read},
		{`"psql" -c 'drop table t'`, update},
		{`psql -c 'drop table t`, unsure},
	} {
		assert.Equal(t, tc.want, inferSQLRequestType(tc.command), tc.command)
	}
}
