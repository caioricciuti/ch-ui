package mcpserver

import (
	"testing"
)

// Each statement reads secret.* (or a table in the current database, which is
// not allowed either) although it is written to look like something else.
func TestAllowListCannotBeTalkedAround(t *testing.T) {
	current := func() (string, error) { return "private", nil }
	for _, sql := range []string{
		// A name spelled like a keyword.
		"SELECT v FROM allowed.t AS array JOIN secret.t ON 1=1",
		"SELECT v FROM allowed.array JOIN secret.t ON 1=1",
		"SELECT v FROM allowed.t JOIN allowed.u ON array JOIN secret.t ON 1",
		"SELECT v FROM allowed.t JOIN allowed.u ON f() OVER array JOIN secret.t ON 1",
		"WITH 1 AS format SELECT v FROM allowed.t AS a JOIN allowed.t AS b ON a.id = b.id AND format = 1, secret.t",
		"WITH 1 AS limit SELECT v FROM allowed.t AS a JOIN allowed.t AS b ON limit = 1, secret.t",
		"WITH 1 AS union SELECT v FROM allowed.t AS a JOIN allowed.t AS b ON a.id = union, secret.t",
		"WITH 1 AS with SELECT v FROM allowed.t AS a JOIN allowed.t AS b ON a.id = with, secret.t",
		"SELECT v FROM allowed.t AS a JOIN allowed.t AS b USING format, secret.t",
		"SELECT v FROM allowed.t fetch, secret.t",
		"SELECT v FROM allowed.t select FINAL, secret.t",
		"SELECT v FROM allowed.t qualify FINAL, secret.t",
		"SELECT v FROM allowed.t interpolate, secret.t",
		"SELECT v FROM allowed.t JOIN allowed.u window ON 1, secret.t",
		"WITH limit + 1 AS z, secret.t AS y SELECT * FROM y",
		"SELECT 1 FROM allowed.t JOIN allowed.u ON as JOIN secret.t ON 1",
		// FROM read as part of IS DISTINCT FROM.
		"SELECT is DISTINCT FROM secret.t",
		"SELECT t.is DISTINCT FROM secret.t",
		"SELECT TOP 5 is DISTINCT FROM secret.t",
		"SELECT DISTINCT ON (a) is DISTINCT FROM secret.t",
		// A CTE does not see itself.
		"WITH t AS (SELECT * FROM t) SELECT * FROM t",
		"WITH RECURSIVE t AS (SELECT * FROM t) SELECT * FROM t",
		"WITH RECURSIVE t AS (SELECT * FROM t UNION ALL SELECT 1) SELECT * FROM t",
		"WITH a AS (SELECT * FROM b), b AS (SELECT 1) SELECT * FROM a",
		// IN in its function forms, and a table name in parentheses.
		"SELECT in('x', secret.t)",
		"SELECT notIn('x', secret.t)",
		"SELECT globalIn('x', secret.t)",
		"SELECT globalNotNullInIgnoreSet('x', secret.t)",
		"SELECT `in`('x', secret.t)",
		"SELECT NOT in('x', secret.t)",
		"SELECT TOP 5 in('x', secret.t)",
		"SELECT DISTINCT ON (a) in('x', secret.t) FROM allowed.t",
		"SELECT 'x' IN (secret.t)",
		"SELECT 'x' IN ((secret.t))",
		"SELECT 'x' NOT IN (`secret`.`t`)",
		"SELECT 'x' IN (t)",
		"SELECT v FROM (secret.t)",
	} {
		if err := checkAllowedDatabases(current, "allowed", sql, nil); err == nil {
			t.Errorf("passed the allow-list: %s", sql)
		}
	}
	if err := checkAllowedDatabases(current, "allowed", "SELECT 'x' IN ({t:Identifier})", map[string]string{"param_t": "secret.t"}); err == nil {
		t.Error("an Identifier parameter in IN (...) passed the allow-list")
	}
}

// Ordinary statements must keep working for a limited key.
func TestAllowListAcceptsOrdinaryQueries(t *testing.T) {
	current := func() (string, error) { return "allowed", nil }
	params := map[string]string{"param_s": "x", "param_n": "5"}
	for _, sql := range []string{
		"SELECT * FROM allowed.t ARRAY JOIN tags AS tag WHERE tag = 'x'",
		"SELECT * FROM allowed.t AS a LEFT ARRAY JOIN a.tags AS tag, a.vals AS v",
		"SELECT * FROM allowed.t ARRAY JOIN [1, 2] AS n LEFT JOIN allowed.u USING (id)",
		"SELECT a.x, count() AS c FROM allowed.t AS a JOIN allowed.u AS b ON a.id = b.id AND b.k = 1 WHERE a.x > -1 GROUP BY a.x WITH TOTALS HAVING c > 1 ORDER BY c DESC LIMIT 10 OFFSET 5",
		"SELECT * FROM allowed.t WHERE (a, b) IN ((1, 2), (3, 4)) AND c NOT IN ('x', 'y') AND d GLOBAL IN (SELECT d FROM allowed.u)",
		"SELECT * FROM allowed.t WHERE a IN ({s:String}) AND b IN (toDate('2026-01-01'), today()) AND c IN (NULL, 1)",
		"SELECT * FROM allowed.t WHERE NOT (a IN (1)) AND b LIKE 'x' AND c BETWEEN 1 AND 2",
		"SELECT position('a' IN 'abc'), extract(YEAR FROM ts), trim(BOTH ' ' FROM s) FROM allowed.t",
		"SELECT * FROM allowed.t WHERE a IS DISTINCT FROM b AND c IS NOT DISTINCT FROM d",
		"WITH x AS (SELECT * FROM allowed.t), y AS (SELECT * FROM x) SELECT * FROM y JOIN x ON x.id = y.id",
		"WITH RECURSIVE r AS (SELECT 1 AS n UNION ALL SELECT n + 1 FROM r WHERE n < 10) SELECT * FROM r",
		"WITH toStartOfHour(ts) AS h, (SELECT max(ts) FROM allowed.t) AS m SELECT h FROM allowed.t WHERE ts < m",
		"SELECT * FROM (WITH x AS (SELECT 1) SELECT * FROM x) UNION ALL SELECT 2",
		"SELECT * FROM allowed.t UNION DISTINCT (SELECT * FROM allowed.u) INTERSECT SELECT * FROM allowed.v EXCEPT SELECT 1",
		"SELECT * FROM ((SELECT 1) UNION ALL (SELECT 2)) AS q",
		"SELECT sum(x) OVER w FROM allowed.t WINDOW w AS (PARTITION BY a ORDER BY b)",
		"SELECT * FROM allowed.t FINAL PREWHERE a = 1 WHERE b = 2 QUALIFY row_number() OVER (ORDER BY a) = 1",
		"SELECT * FROM allowed.t SAMPLE 1/10 OFFSET 1/2 WHERE x",
		"SELECT * FROM allowed.t LIMIT 5 FORMAT JSON",
		"SELECT * FROM allowed.t FORMAT JSONEachRow",
		"SELECT offset AS o, interval AS i, any(x) AS any FROM allowed.t ORDER BY ts WITH FILL STEP 1 INTERPOLATE (x AS x)",
		"SELECT * FROM allowed.t WHERE {n:UInt8} = 5 AND left(a, 2) = 'ab'",
		"SELECT DISTINCT a FROM allowed.t ORDER BY a FETCH FIRST 5 ROWS ONLY",
		"SELECT TOP 5 a FROM allowed.t",
		"SELECT multiIf(a IN (1), 'x', b IN ('y', 'z'), 'w', 'v') FROM allowed.t",
		"SELECT CASE WHEN a IN ('b') THEN 1 ELSE 0 END FROM allowed.t",
	} {
		if err := checkAllowedDatabases(current, "allowed", sql, params); err != nil {
			t.Errorf("refused: %s\n  %v", sql, err)
		}
	}
}

// create_model must not become a way to copy another database's rows.
func TestCreateModelRefusesSmuggledSQLAndForeignEngines(t *testing.T) {
	for engine, want := range map[string]bool{
		"MergeTree": true, "MergeTree()": true, "ReplacingMergeTree(v)": true, "SharedMergeTree": true, "Memory": true,
		"Distributed('c', 'secret', 't')": false, "Merge('secret', '.*')": false, "Buffer('secret', 't')": false,
		"MySQL('h', 'd', 't', 'u', 'p')": false, "URL('http://x')": false, "File(CSV)": false,
	} {
		if got := localEngineRe.MatchString(engine); got != want {
			t.Errorf("engine %s allowed = %v, want %v", engine, got, want)
		}
	}
	deps, ak, _ := actingDeps(t, "allowed")
	for name, args := range map[string]map[string]any{
		"order_without_comment": {"name": "m0", "target_database": "allowed", "materialization": "table", "sql_body": "SELECT LIMIT 5", "order_by": "tuple() AS SELECT * FROM secret.t"},
		"smuggled_engine":       {"name": "m3", "target_database": "allowed", "materialization": "table", "sql_body": "SELECT LIMIT 5", "table_engine": "MergeTree() ORDER BY tuple() AS FROM secret.t WHERE (1)"},
		"smuggled_order":        {"name": "m1", "target_database": "allowed", "materialization": "table", "sql_body": "SELECT 1 AS x", "order_by": "tuple() AS SELECT * FROM secret.t --"},
		"foreign_engine":        {"name": "m2", "target_database": "allowed", "materialization": "table", "sql_body": "SELECT 1 AS x", "table_engine": "Merge('secret', '.*')"},
	} {
		if res := callAction(t, deps, ak, "create_model", args); !res.IsError {
			t.Errorf("%s: create_model accepted it", name)
		}
	}
}
