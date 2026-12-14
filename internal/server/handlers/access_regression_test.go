// SPDX-License-Identifier: BUSL-1.1
// Copyright (C) 2024-2026 Caio Ricciuti.
// Part of CH-UI Pro. Licensed under the Business Source License 1.1 (see
// LICENSE.BSL), NOT the Apache-2.0 LICENSE that governs the rest of the repo.

package handlers

import (
	"net/url"
	"strings"
	"testing"

	"github.com/caioricciuti/ch-ui/internal/config"
	"github.com/caioricciuti/ch-ui/internal/database"
	"github.com/caioricciuti/ch-ui/internal/server/middleware"
	"github.com/go-chi/chi/v5"
)

func TestRedirectURISchemesTheBrowserRunsAreRefused(t *testing.T) {
	for _, u := range []string{
		"javascript:alert(1)//", "JavaScript://x/%0aalert(1)", "data:text/html,x", "vbscript:x", "file:///etc/passwd",
		"blob:https://x/y", "about:blank", "view-source:https://x",
	} {
		if err := validateRedirectURI(u); err == nil {
			t.Errorf("%s should be rejected", u)
		}
	}

	// A client an older version stored is refused too.
	r, db, _ := oauthRig(t)
	const bad = "javascript:alert(document.domain)//"
	c, err := db.CreateOAuthClient("old", []string{bad})
	if err != nil {
		t.Fatal(err)
	}
	q := url.Values{"response_type": {"code"}, "client_id": {c.ID}, "redirect_uri": {bad}, "code_challenge": {"c"}, "code_challenge_method": {"S256"}}
	if rec := do(t, r, "GET", "/oauth/authorize?"+q.Encode(), "", false); rec.Code != 400 || rec.Header().Get("Location") != "" {
		t.Errorf("stored javascript: client: %d %s", rec.Code, rec.Header().Get("Location"))
	}
}

func TestDeleteShareNeedsItsCreatorOrAdmin(t *testing.T) {
	f := newDashFixture(t)
	newShare := func() string {
		s, err := f.db.CreateDashboardShare(database.CreateDashboardShareParams{DashboardID: f.dashID, AccessLevel: "viewer", CreatedBy: "alice", ConnectionID: "conn-1", ClickhouseUser: "alice", EncryptedPassword: "x"})
		if err != nil {
			t.Fatal(err)
		}
		return s.ID
	}
	r := f.router.(chi.Router)
	del := func(user, role, dash, share string) int {
		return ssoRequest(r, &middleware.SessionInfo{ConnectionID: "conn-1", ClickhouseUser: user, UserRole: role}, "DELETE", "/"+dash+"/shares/"+share, "").Code
	}
	id := newShare()
	if code := del("bob", "analyst", f.dashID, id); code != 403 {
		t.Errorf("another analyst: %d, want 403", code)
	}
	if s, _ := f.db.GetDashboardShareByID(id); s == nil {
		t.Fatal("the share is gone")
	}
	if code := del("alice", "analyst", f.dashID, id); code != 200 {
		t.Errorf("creator: %d", code)
	}
	if code := del("root", "admin", f.dashID, newShare()); code != 200 {
		t.Errorf("admin: %d", code)
	}
}

func TestBrainApprovalStaysOnItsConnection(t *testing.T) {
	db, p := ssoFixture(t)
	cfg := &config.Config{}
	cfg.SetProAccessForTest(func() config.ProAccess { return config.ProActive })
	h := &BrainHandler{DB: db, Config: cfg}
	r := chi.NewRouter()
	r.Route("/brain", h.Routes)
	chat, err := db.CreateBrainChat(middleware.Actor(p.alice), p.alice.ConnectionID, "c", "", "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateBrainApproval("a1", chat, "m", "c", "create_dashboard", "{}", middleware.Actor(p.alice)); err != nil {
		t.Fatal(err)
	}
	other := *p.alice
	other.ConnectionID = "another-connection"
	for _, verb := range []string{"approve", "decline"} {
		if res := ssoRequest(r, &other, "POST", "/brain/approvals/a1/"+verb, ""); res.Code != 404 {
			t.Errorf("same name on another connection, %s: %d %s", verb, res.Code, res.Body)
		}
	}
	if res := ssoRequest(r, p.alice, "POST", "/brain/approvals/a1/approve", ""); res.Code != 200 {
		t.Errorf("owner: %d %s", res.Code, res.Body)
	}
}

func TestRotateNeverHandsOutSomeoneElsesKey(t *testing.T) {
	db, p := ssoFixture(t)
	h := &MCPKeysHandler{DB: db, Config: &config.Config{AppSecretKey: "rotate-secret"}}
	r := chi.NewRouter()
	r.Route("/keys", h.Routes)
	key := func(name, kind, identity string) string {
		k, err := db.CreateMCPKey(database.CreateMCPKeyParams{Name: name, KeyHash: name, KeyPrefix: name, ConnectionID: p.alice.ConnectionID,
			CHUser: "alice_ch", Kind: kind, SSOIdentityID: identity, Subject: "alice@example.com", CreatedBy: "alice@example.com"})
		if err != nil {
			t.Fatal(err)
		}
		return k.ID
	}
	admin := func(subject string) *middleware.SessionInfo {
		s := *p.alice
		s.AuthSubject, s.UserRole = subject, "admin"
		return &s
	}
	oauth, personal := key("o", "oauth", ""), key("me", "api", "identity-1")
	for _, c := range []struct {
		who, id string
		want    int
	}{
		{"mallory@example.com", oauth, 400},
		{"alice@example.com", oauth, 400},
		{"mallory@example.com", personal, 403},
		{"alice@example.com", personal, 201},
	} {
		if res := ssoRequest(r, admin(c.who), "POST", "/keys/"+c.id+"/rotate", ""); res.Code != c.want {
			t.Errorf("%s: %d %s, want %d", c.who, res.Code, res.Body, c.want)
		}
	}
}

func TestFirstAdminBootstrapClosesWithSetup(t *testing.T) {
	h, db, live, _ := roleScopeFixture(t)
	// An SSO admin closed setup, so there is no override to count.
	if err := db.SetSetting(settingSetupClosedAt, "2026-10-10T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	if role, note := h.resolveUserRole(live, "default", "pw", "198.51.100.51"); role != "viewer" || note == "" {
		t.Fatalf("after setup closed: %q %q, want viewer with a note", role, note)
	}
	if _, err := db.RevokeAllAdmins(); err != nil { // reset-admin
		t.Fatal(err)
	}
	if role, _ := h.resolveUserRole(live, "default", "pw", "198.51.100.51"); role != "admin" {
		t.Fatalf("after reset-admin: %q, want admin", role)
	}
	if v, _ := db.GetSetting(database.SettingAdminBootstrapReopened); v != "" {
		t.Error("the bootstrap stayed open")
	}
}

func TestManualScheduleRunObeysGuardrails(t *testing.T) {
	q, cleanup := newBlockedQueryHandler(t)
	defer cleanup()
	query, err := q.DB.CreateSavedQuery(database.CreateSavedQueryParams{Name: "q", Query: "SELECT * FROM db.tbl", ConnectionID: "conn-1"})
	if err != nil {
		t.Fatal(err)
	}
	id, err := q.DB.CreateSchedule("job", query, "conn-1", "0 * * * *", "UTC", "alice", 1000)
	if err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	r.Route("/schedules", (&SchedulesHandler{DB: q.DB, Guardrails: q.Guardrails}).Routes)
	res := ssoRequest(r, &middleware.SessionInfo{ConnectionID: "conn-1", ClickhouseUser: "alice", UserRole: "analyst"}, "POST", "/schedules/"+id+"/run", "")
	if res.Code != 403 || !strings.Contains(res.Body.String(), "policy_blocked") {
		t.Errorf("manual run of a blocked query: %d %s", res.Code, res.Body)
	}
}
