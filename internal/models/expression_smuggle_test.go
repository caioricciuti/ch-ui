package models

import "testing"

func TestValidateExpressionKeepsQueriesOut(t *testing.T) {
	for _, s := range []string{
		"tuple() AS SELECT * FROM secret.t",
		"tuple()\nas\nselect 1",
		"tuple() AS FROM secret.t",
		"tuple() AS secret.t",
		"(SELECT 1)",
		"$$'$$ AS SELECT * FROM secret.t WHERE '' = $$'$$",
		"a # b",
		"tuple() ‘x’",
	} {
		if err := ValidateExpression("ORDER BY", s); err == nil {
			t.Errorf("accepted %q", s)
		}
	}
	for _, s := range []string{
		"", "tuple()", "(id, toDate(ts))", "id, ts DESC", "toYYYYMM(ts)", "extract(YEAR FROM ts)", "CAST(x AS Date)",
		"`from`, `as`, `select`", "selected, from_id, as_of", "'$ # select', 'é'", "ReplacingMergeTree(ver)",
		"ReplicatedMergeTree('/clickhouse/tables/{shard}/t', '{replica}')", "id SETTINGS index_granularity = 1024",
	} {
		if err := ValidateExpression("ORDER BY", s); err != nil {
			t.Errorf("refused %q: %v", s, err)
		}
	}
}
