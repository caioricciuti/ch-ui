// Package sqlredact masks credentials in SQL before it is stored in the query
// history or the audit log.
package sqlredact

import "regexp"

const masked = "'[REDACTED]'"

var (
	// IDENTIFIED [WITH method] BY <password>, quoted or not.
	identifiedBy = regexp.MustCompile(`(?i)(IDENTIFIED(?:\s+WITH\s+\w+)?\s+BY\s+)('(?:[^'\\]|\\.)*'|\S+)`)
	// The further methods of one user: ..., bcrypt_password BY '...' SALT '...'.
	identified = regexp.MustCompile(`(?i)\bIDENTIFIED\b`)
	bySecret   = regexp.MustCompile(`(?i)\b((?:BY|SALT)\s+)'(?:[^'\\]|\\.)*'`)
	// password = '...', kafka_sasl_password = '...', secret_access_key = '...'.
	secretSetting = regexp.MustCompile(`(?i)(\w*(?:password|secret|access_key|account_key)\w*\s*=\s*)'(?:[^'\\]|\\.)*'`)
	// Statements, engines and table functions that take credentials among
	// their arguments. The suffix covers Cluster, Queue and storage variants.
	carriesCredentials = regexp.MustCompile(`(?i)\b(?:` +
		`(?:s3|gcs|azure|deltaLake|iceberg|hudi|paimon|mysql|postgresql|materialized(?:mysql|postgresql)|mongodb|redis|odbc|jdbc|remote|rabbitmq|nats|sqlserver)\w*\s*\(` +
		`|headers\s*\(|(?:CREATE|ALTER)\s+NAMED\s+COLLECTION\b` +
		`|SOURCE\s*\()`)
	literal = regexp.MustCompile(`(?s)'(?:[^'\\]|\\.)*'|\$\w*\$.*?\$\w*\$`)
)

// Mask hides passwords where SQL names them, and every string literal when
// the statement uses something that takes credentials as plain arguments.
func Mask(q string) string {
	if identified.MatchString(q) {
		q = identifiedBy.ReplaceAllString(q, "${1}"+masked)
		q = bySecret.ReplaceAllString(q, "${1}"+masked)
	}
	q = secretSetting.ReplaceAllString(q, "${1}"+masked)
	if carriesCredentials.MatchString(q) {
		q = MaskLiterals(q)
	}
	return q
}

// MaskLiterals hides every string literal.
func MaskLiterals(q string) string { return literal.ReplaceAllString(q, masked) }
