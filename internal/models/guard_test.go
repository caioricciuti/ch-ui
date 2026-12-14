package models

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/caioricciuti/ch-ui/internal/testutil"
	"github.com/caioricciuti/ch-ui/internal/tunnel"
)

func TestModelRunObeysGuardrails(t *testing.T) {
	db, conn := testutil.WorkerDB(t)
	agent := testutil.NewWorkerAgent(t, db, func(tunnel.GatewayMessage) *tunnel.AgentMessage {
		return &tunnel.AgentMessage{Type: "query_result", Data: json.RawMessage(`[]`)}
	})
	for name, sql := range map[string]string{"fine": "SELECT 1 AS x", "blocked": "SELECT * FROM secret.t"} {
		if _, err := db.CreateModel(conn, name, "", "default", "view", sql, "", "", "admin"); err != nil {
			t.Fatal(err)
		}
	}
	r := NewRunner(db, agent.Gateway, "test-secret")
	r.Guard = func(c, user, sql, endpoint string) error {
		if c != conn || user != "svc" || endpoint != "model" {
			t.Errorf("guard got %q %q %q", c, user, endpoint)
		}
		if strings.Contains(sql, "secret") {
			return errors.New("blocked by governance policy")
		}
		return nil
	}
	_, err := r.Run(conn, RunOptions{TriggeredBy: "test", Credentials: &Credentials{User: "svc", Password: "pw"}})
	var failed *RunFailedError
	if !errors.As(err, &failed) || failed.Failed != 1 || failed.Status != "partial" {
		t.Fatalf("run: %v, want one failed model", err)
	}
	built := false
	for _, m := range agent.Messages() {
		if strings.Contains(m.SQL, "secret") {
			t.Errorf("a blocked model reached ClickHouse: %s", m.SQL)
		}
		built = built || strings.Contains(m.SQL, "SELECT 1 AS x")
	}
	if !built {
		t.Error("the allowed model was not built")
	}
}
