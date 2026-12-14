// SPDX-License-Identifier: BUSL-1.1
// Copyright (C) 2024-2026 Caio Ricciuti.
// Part of CH-UI Pro. Licensed under the Business Source License 1.1 (see
// LICENSE.BSL), NOT the Apache-2.0 LICENSE that governs the rest of the repo.

package scheduler

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/caioricciuti/ch-ui/internal/crypto"
	"github.com/caioricciuti/ch-ui/internal/database"
	"github.com/caioricciuti/ch-ui/internal/testutil"
	"github.com/caioricciuti/ch-ui/internal/tunnel"
)

func TestScheduledRunObeysGuardrails(t *testing.T) {
	db, conn := testutil.WorkerDB(t)
	agent := testutil.NewWorkerAgent(t, db, func(tunnel.GatewayMessage) *tunnel.AgentMessage {
		return &tunnel.AgentMessage{Type: "query_result", Data: json.RawMessage(`[]`)}
	})
	enc, err := crypto.Encrypt("pw", "test-secret")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetBackgroundCredential(conn, database.BackgroundCredential{Worker: "schedule", Mode: "service_account", Username: "svc", EncryptedPassword: enc}); err != nil {
		t.Fatal(err)
	}
	r := NewRunner(db, agent.Gateway, "test-secret", func() bool { return true })
	r.Guard = func(c, user, sql, endpoint string) error {
		if c != conn || user != "svc" || endpoint != "schedule" {
			t.Errorf("guard got %q %q %q", c, user, endpoint)
		}
		if strings.Contains(sql, "secret") {
			return errors.New("blocked by governance policy")
		}
		return nil
	}
	for sql, want := range map[string]string{"SELECT * FROM secret.t": "error", "SELECT 1": "success"} {
		q, err := db.CreateSavedQuery(database.CreateSavedQueryParams{Name: sql, Query: sql, ConnectionID: conn})
		if err != nil {
			t.Fatal(err)
		}
		id, err := db.CreateSchedule(sql, q, conn, "* * * * *", "UTC", "admin", 1000)
		if err != nil {
			t.Fatal(err)
		}
		job, err := db.GetScheduleByID(id)
		if err != nil {
			t.Fatal(err)
		}
		r.runSchedule(*job)
		runs, err := db.GetScheduleRuns(id, 1, 0)
		if err != nil || len(runs) != 1 || runs[0].Status != want {
			t.Errorf("%s: %+v %v, want %s", sql, runs, err, want)
		}
	}
	for _, m := range agent.Messages() {
		if m.Type == "query" && strings.Contains(m.SQL, "secret") {
			t.Errorf("a blocked query reached ClickHouse: %s", m.SQL)
		}
	}
}
