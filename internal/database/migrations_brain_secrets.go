package database

import (
	"fmt"
	"strings"
)

// brainPipelineSecretKeys are the pipeline config keys that hold credentials.
// They must match secretFields in internal/pipelines/secrets.go, which
// imports this package.
var brainPipelineSecretKeys = []string{"password", "sasl_password", "secret_key", "access_key", "connection_string", "api_key", "auth_token"}

// migrateBrainPipelineSecrets masks the pipeline secrets older versions kept
// in the arguments of Brain's configure_pipeline calls, in the approval queue
// and in the tool call history. Idempotent: safe to run on every start.
func (db *DB) migrateBrainPipelineSecrets() error {
	var masks strings.Builder
	for _, side := range []string{"source", "sink"} {
		for _, k := range brainPipelineSecretKeys {
			fmt.Fprintf(&masks, ", '$.%s.config.%s', '***'", side, k)
		}
	}
	for table, column := range map[string]string{"brain_approvals": "args_json", "brain_tool_calls": "input_json"} {
		// json_replace only touches keys that exist.
		if _, err := db.conn.Exec(fmt.Sprintf(
			`UPDATE %[1]s SET %[2]s = CASE WHEN json_valid(%[2]s) THEN json_replace(%[2]s%[3]s) ELSE '{}' END WHERE tool_name = 'configure_pipeline'`,
			table, column, masks.String())); err != nil {
			return fmt.Errorf("mask brain pipeline secrets in %s: %w", table, err)
		}
	}
	return nil
}
