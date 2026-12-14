package sqlredact

import (
	"strings"
	"testing"
)

func TestMaskHidesCredentials(t *testing.T) {
	for _, q := range []string{
		"CREATE USER a IDENTIFIED BY 'hunter2'",
		"CREATE USER a IDENTIFIED WITH plaintext_password BY 'x', bcrypt_password BY 'hunter2'",
		"CREATE USER a IDENTIFIED WITH sha256_hash BY 'x' SALT 'hunter2'",
		"CREATE USER a IDENTIFIED BY $$hunter2$$",
		"CREATE NAMED COLLECTION c AS url = 'http://x', key = 'hunter2'",
		"ALTER  NAMED COLLECTION c SET k = 'hunter2' OVERRIDABLE",
		"CREATE DICTIONARY d (id UInt64) PRIMARY KEY id SOURCE(CLICKHOUSE(USER 'u' PASSWORD 'hunter2' DB 'x'))",
		"SELECT * FROM url('http://x', CSV, headers('Authorization' = 'hunter2'))",
		"SELECT * FROM azureBlobStorageCluster('c', 'hunter2', 'x')",
		"SELECT * FROM icebergS3('x', 'hunter2')",
		"SELECT * FROM s3('x', 'k', $$hunter2$$)",
		"CREATE TABLE q (a Int) ENGINE = Kafka SETTINGS kafka_sasl_password = 'hunter2'",
		"CREATE TABLE q (a Int) ENGINE = S3Queue('x', 'k', 'hunter2')",
		"SELECT 1 SETTINGS s3_secret = 'it\\'s hunter2'",
	} {
		if got := Mask(q); strings.Contains(got, "hunter2") {
			t.Errorf("still readable: %s", got)
		}
	}
	for _, q := range []string{
		"SELECT name FROM events WHERE type = 'click' ORDER BY name",
		"SELECT * FROM url('https://example.com/data.csv', CSV)",
		"SELECT source, remote_addr FROM t WHERE source = 'web'",
	} {
		if got := Mask(q); got != q {
			t.Errorf("changed %s\n     to %s", q, got)
		}
	}
}
