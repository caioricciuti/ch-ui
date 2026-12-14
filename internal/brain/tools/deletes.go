// SPDX-License-Identifier: BUSL-1.1
// Copyright (C) 2024-2026 Caio Ricciuti.
// Part of CH-UI Pro. Licensed under the Business Source License 1.1 (see
// LICENSE.BSL), NOT the Apache-2.0 LICENSE that governs the rest of the repo.

package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/caioricciuti/ch-ui/internal/database"
)

func RegisterDeletes(r *Registry) {
	r.Register(deleteDashboard)
	r.Register(deleteDashboardPanel)
	r.Register(deleteModel)
	r.Register(deleteSavedQuery)
	r.Register(deletePipeline)
}

func idArgSchema() json.RawMessage {
	return mustJSON(map[string]any{
		"type":     "object",
		"required": []string{"id"},
		"properties": map[string]any{
			"id": map[string]any{"type": "string"},
		},
	})
}

func decodeIDArg(args json.RawMessage) (string, error) {
	var in struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return "", fmt.Errorf("invalid args: %w", err)
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return "", errors.New("id is required")
	}
	return id, nil
}

var deleteDashboard = Tool{
	Name:             "delete_dashboard",
	AuditAction:      "dashboard.deleted",
	Description:      "Delete a dashboard AND all its panels. Irreversible. Call list_dashboards first if you're not certain of the id.",
	RequiresApproval: true,
	Parameters:       idArgSchema(),
	Handler: func(tctx Context, args json.RawMessage) (any, error) {
		id, err := decodeIDArg(args)
		if err != nil {
			return nil, err
		}
		d, err := tctx.DB.GetDashboardByID(id)
		if err != nil {
			return nil, fmt.Errorf("lookup dashboard: %w", err)
		}
		if d == nil {
			return nil, fmt.Errorf("dashboard %s not found", id)
		}
		if err := tctx.DB.DeleteDashboard(id); err != nil {
			return nil, fmt.Errorf("delete dashboard: %w", err)
		}
		return map[string]any{"deleted": true, "dashboard_id": id, "name": d.Name}, nil
	},
}

var deleteDashboardPanel = Tool{
	Name:             "delete_dashboard_panel",
	AuditAction:      "panel.deleted",
	Description:      "Delete a single panel from a dashboard. Use after get_dashboard to find the panel id.",
	RequiresApproval: true,
	Parameters:       idArgSchema(),
	Handler: func(tctx Context, args json.RawMessage) (any, error) {
		id, err := decodeIDArg(args)
		if err != nil {
			return nil, err
		}
		p, err := tctx.DB.GetPanelByID(id)
		if err != nil {
			return nil, fmt.Errorf("lookup panel: %w", err)
		}
		if p == nil {
			return nil, fmt.Errorf("panel %s not found", id)
		}
		recordBaselineVersion(tctx, p.DashboardID)
		if err := tctx.DB.DeletePanel(id); err != nil {
			return nil, fmt.Errorf("delete panel: %w", err)
		}
		if _, err := tctx.DB.RecordDashboardVersion(p.DashboardID, tctx.Username, ""); err != nil {
			slog.Warn("Failed to record dashboard version", "error", err, "id", p.DashboardID)
		}
		return map[string]any{"deleted": true, "panel_id": id, "name": p.Name}, nil
	},
}

var deleteModel = Tool{
	Name:             "delete_model",
	Description:      "Delete a dbt-style model. Does NOT drop the target ClickHouse table — the user must do that separately if desired.",
	RequiresApproval: true,
	Parameters:       idArgSchema(),
	Handler: func(tctx Context, args json.RawMessage) (any, error) {
		id, err := decodeIDArg(args)
		if err != nil {
			return nil, err
		}
		current, err := tctx.DB.GetModelByID(id)
		if err != nil {
			return nil, fmt.Errorf("lookup model: %w", err)
		}
		if current == nil || current.ConnectionID != tctx.ConnectionID {
			return nil, fmt.Errorf("model %s not found", id)
		}
		if current.Source == "github" {
			return nil, errors.New("this model is managed by GitHub; remove it from the repository and sync again")
		}
		if err := tctx.DB.DeleteModel(id); err != nil {
			return nil, fmt.Errorf("delete model: %w", err)
		}
		return map[string]any{"deleted": true, "model_id": id, "name": current.Name}, nil
	},
}

var deleteSavedQuery = Tool{
	Name:             "delete_saved_query",
	AuditAction:      "saved_query.deleted",
	Description:      "Delete a saved query.",
	RequiresApproval: true,
	Parameters:       idArgSchema(),
	Handler: func(tctx Context, args json.RawMessage) (any, error) {
		id, err := decodeIDArg(args)
		if err != nil {
			return nil, err
		}
		viewer := savedQueryViewer(tctx)
		sq, err := tctx.DB.GetSavedQueryVisibleTo(id, viewer)
		if err != nil {
			return nil, fmt.Errorf("lookup saved query: %w", err)
		}
		if sq == nil {
			return nil, fmt.Errorf("saved query %s not found", id)
		}
		if !database.CanEditSavedQuery(sq, viewer) {
			return nil, errors.New("only the owner or an admin can delete this saved query")
		}
		if err := tctx.DB.DeleteSavedQuery(id); err != nil {
			return nil, fmt.Errorf("delete saved query: %w", err)
		}
		return map[string]any{"deleted": true, "saved_query_id": id, "name": sq.Name}, nil
	},
}

var deletePipeline = Tool{
	Name:             "delete_pipeline",
	AuditAction:      "pipeline.deleted",
	Description:      "Delete a pipeline AND its graph (nodes/edges/runs). Stop the pipeline first if it's running.",
	RequiresApproval: true,
	Parameters:       idArgSchema(),
	Handler: func(tctx Context, args json.RawMessage) (any, error) {
		id, err := decodeIDArg(args)
		if err != nil {
			return nil, err
		}
		p, err := pipelineOnConnection(tctx, id)
		if err != nil {
			return nil, err
		}
		if pipelineActive(p) {
			return nil, errors.New("the pipeline is running; stop it on the Pipelines page first")
		}
		if err := tctx.DB.DeletePipeline(id); err != nil {
			return nil, fmt.Errorf("delete pipeline: %w", err)
		}
		if tctx.DropSpool != nil {
			if err := tctx.DropSpool(id); err != nil {
				slog.Warn("Failed to drop the pipeline's ingest spool", "error", err, "id", id)
			}
		}
		return map[string]any{"deleted": true, "pipeline_id": id, "name": p.Name}, nil
	},
}

// recordBaselineVersion stores the dashboard as it is when it has no history
// yet, so the change that follows can be undone.
func recordBaselineVersion(tctx Context, dashboardID string) {
	if has, err := tctx.DB.HasDashboardVersions(dashboardID); err == nil && !has {
		if _, err := tctx.DB.RecordDashboardVersion(dashboardID, "", "Before first recorded change"); err != nil {
			slog.Warn("Failed to record baseline dashboard version", "error", err, "id", dashboardID)
		}
	}
}

// DeleteTarget names the object a delete call would remove, read from the
// database, so the person approves a name rather than the model's word and an
// id. Empty for other tools.
func DeleteTarget(tctx Context, tool string, args json.RawMessage) string {
	if !strings.HasPrefix(tool, "delete_") || tctx.DB == nil {
		return ""
	}
	const missing = "not found"
	id, err := decodeIDArg(args)
	if err != nil {
		return missing
	}
	switch tool {
	case deleteDashboard.Name:
		if d, err := tctx.DB.GetDashboardByID(id); err == nil && d != nil {
			return d.Name
		}
	case deleteDashboardPanel.Name:
		if p, err := tctx.DB.GetPanelByID(id); err == nil && p != nil {
			if d, err := tctx.DB.GetDashboardByID(p.DashboardID); err == nil && d != nil {
				return p.Name + " on " + d.Name
			}
			return p.Name
		}
	case deleteModel.Name:
		if m, err := tctx.DB.GetModelByID(id); err == nil && m != nil && m.ConnectionID == tctx.ConnectionID {
			return m.Name
		}
	case deleteSavedQuery.Name:
		if sq, err := tctx.DB.GetSavedQueryVisibleTo(id, savedQueryViewer(tctx)); err == nil && sq != nil {
			return sq.Name
		}
	case deletePipeline.Name:
		if p, err := pipelineOnConnection(tctx, id); err == nil {
			return p.Name
		}
	}
	return missing
}
