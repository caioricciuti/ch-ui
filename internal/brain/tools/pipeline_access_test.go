// SPDX-License-Identifier: BUSL-1.1
// Copyright (C) 2024-2026 Caio Ricciuti.
// Part of CH-UI Pro. Licensed under the Business Source License 1.1 (see
// LICENSE.BSL), NOT the Apache-2.0 LICENSE that governs the rest of the repo.

package tools

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/caioricciuti/ch-ui/internal/database"
	"github.com/caioricciuti/ch-ui/internal/database/dbtest"
	"github.com/caioricciuti/ch-ui/internal/pipelines"
)

type pipelineRig struct {
	db      *database.DB
	dir     string
	mine    string // connection the person is on
	theirs  string
	started []string
	reg     *Registry
}

func newPipelineRig(t *testing.T) *pipelineRig {
	t.Helper()
	dir := t.TempDir()
	db, err := dbtest.OpenIn(t, dir, "ch-ui.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	rig := &pipelineRig{db: db, dir: dir, reg: New()}
	for name, id := range map[string]*string{"mine": &rig.mine, "theirs": &rig.theirs} {
		if *id, err = db.CreateConnection(database.CreateConnectionParams{Name: name, TunnelToken: name}); err != nil {
			t.Fatal(err)
		}
	}
	RegisterPipeline(rig.reg)
	RegisterDeletes(rig.reg)
	RegisterAwareness(rig.reg)
	return rig
}

func (rig *pipelineRig) run(t *testing.T, role, tool string, args any) (string, error) {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	out, err := rig.reg.Execute(Context{
		Ctx: t.Context(), ConnectionID: rig.mine, Username: "someone", Role: role, DB: rig.db,
		SecretKey: "key", DataDir: rig.dir,
		StartPipeline: func(id string) error { rig.started = append(rig.started, id); return nil },
	}, tool, raw)
	return string(out), err
}

func (rig *pipelineRig) pipeline(t *testing.T, conn, name string) string {
	t.Helper()
	id, err := rig.db.CreatePipeline(name, "", conn, "x")
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func wiring(id, nodeType string, cfg map[string]any) map[string]any {
	return map[string]any{
		"pipeline_id": id,
		"source":      map[string]any{"node_type": nodeType, "config": cfg},
		"sink":        map[string]any{"node_type": "sink_clickhouse", "config": map[string]any{"database": "d", "table": "t"}},
	}
}

func TestBrainSQLiteSourceIsAdminOnly(t *testing.T) {
	rig := newPipelineRig(t)
	id := rig.pipeline(t, rig.mine, "p")
	sqlite := func(path string) map[string]any {
		return wiring(id, "source_database", map[string]any{"db_type": "sqlite", "connection_string": path, "query": "SELECT 1"})
	}
	outside := filepath.Join(t.TempDir(), "app.db")
	own := filepath.Join(rig.dir, "ch-ui.db")

	if _, err := rig.run(t, "analyst", "configure_pipeline", sqlite(outside)); !errors.Is(err, pipelines.ErrSQLiteAdminOnly) {
		t.Fatalf("analyst configure: %v", err)
	}
	for _, path := range []string{own, "file:" + strings.ReplaceAll(own, "/", "%2F") + "?mode=ro"} {
		if _, err := rig.run(t, "admin", "configure_pipeline", sqlite(path)); err == nil {
			t.Fatalf("admin configured CH-UI's own database: %s", path)
		}
	}
	if _, err := rig.run(t, "admin", "configure_pipeline", sqlite(outside)); err != nil {
		t.Fatalf("admin configure: %v", err)
	}
	if _, err := rig.run(t, "analyst", "start_pipeline", map[string]any{"pipeline_id": id}); !errors.Is(err, pipelines.ErrSQLiteAdminOnly) || len(rig.started) != 0 {
		t.Fatalf("analyst start: %v, started %v", err, rig.started)
	}
	if _, err := rig.run(t, "admin", "start_pipeline", map[string]any{"pipeline_id": id}); err != nil || len(rig.started) != 1 {
		t.Fatalf("admin start: %v", err)
	}
}

func TestBrainPipelinesStayOnTheConnection(t *testing.T) {
	rig := newPipelineRig(t)
	id := rig.pipeline(t, rig.theirs, "their-pipeline")
	for tool, args := range map[string]any{
		"get_pipeline_graph": map[string]any{"pipeline_id": id},
		"configure_pipeline": wiring(id, "source_webhook", map[string]any{}),
		"start_pipeline":     map[string]any{"pipeline_id": id},
		"delete_pipeline":    map[string]any{"id": id},
	} {
		if _, err := rig.run(t, "admin", tool, args); err == nil || !strings.Contains(err.Error(), "not found") {
			t.Errorf("%s on another connection: %v", tool, err)
		}
	}
	if p, err := rig.db.GetPipelineByID(id); err != nil || p == nil {
		t.Fatalf("pipeline gone: %v", err)
	}
	if len(rig.started) != 0 {
		t.Errorf("started %v", rig.started)
	}
	if out, err := rig.run(t, "admin", "list_pipelines", map[string]any{}); err != nil || strings.Contains(out, id) {
		t.Errorf("list shows another connection: %s, %v", out, err)
	}
}

func TestBrainPipelineSecretsAreEncrypted(t *testing.T) {
	rig := newPipelineRig(t)
	id := rig.pipeline(t, rig.mine, "s3")
	cfg := map[string]any{"bucket": "b", "access_key": "AKIAPLAIN", "secret_key": "s3cr3t", "format": "json"}
	if _, err := rig.run(t, "analyst", "configure_pipeline", wiring(id, "source_s3", cfg)); err != nil {
		t.Fatal(err)
	}
	nodes, _, err := rig.db.GetPipelineGraph(id)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range nodes {
		if strings.Contains(n.ConfigEncrypted, "AKIAPLAIN") || strings.Contains(n.ConfigEncrypted, "s3cr3t") {
			t.Errorf("stored in plaintext: %s", n.ConfigEncrypted)
		}
	}
	if out, err := rig.run(t, "viewer", "get_pipeline_graph", map[string]any{"pipeline_id": id}); err != nil || strings.Contains(out, "AKIA") || strings.Contains(out, "enc:v1") {
		t.Errorf("graph shows a secret: %s, %v", out, err)
	}
	cfg["secret_key"] = pipelines.SecretMask
	if _, err := rig.run(t, "analyst", "configure_pipeline", wiring(id, "source_s3", cfg)); err == nil {
		t.Error("accepted a masked secret")
	}
}

func TestBrainWritesAreAudited(t *testing.T) {
	rig := newPipelineRig(t)
	id := rig.pipeline(t, rig.mine, "orders")
	if _, err := rig.run(t, "analyst", "delete_pipeline", map[string]any{"id": id}); err != nil {
		t.Fatal(err)
	}
	var details string
	if err := rig.db.Conn().QueryRow("SELECT details FROM audit_logs WHERE action = 'pipeline.deleted' AND username = 'someone'").Scan(&details); err != nil {
		t.Fatal(err)
	}
	if details != "orders (via Brain)" {
		t.Errorf("details %q", details)
	}
}

func TestStorableArgsMasksPipelineSecrets(t *testing.T) {
	raw, _ := json.Marshal(wiring("p", "source_s3", map[string]any{"bucket": "b", "access_key": "AKIA", "secret_key": "s3cr3t"}))
	got := StorableArgs("configure_pipeline", string(raw))
	if strings.Contains(got, "AKIA") || strings.Contains(got, "s3cr3t") || !strings.Contains(got, `"bucket":"b"`) {
		t.Errorf("stored %s", got)
	}
	if got := StorableArgs("configure_pipeline", `{"secret_key":"s3cr3t"`); got != "{}" {
		t.Errorf("invalid JSON stored as %s", got)
	}
}
