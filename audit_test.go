package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func auditEntries(t *testing.T, f AuditFilter) []AuditEntry {
	t.Helper()
	f.Limit = maxAuditLimit
	out, _, err := NewStore(testPool).AuditLog(context.Background(), f)
	if err != nil {
		t.Fatalf("AuditLog: %v", err)
	}
	return out
}

func onlyEntry(t *testing.T, action string) AuditEntry {
	t.Helper()
	got := auditEntries(t, AuditFilter{Action: action})
	if len(got) != 1 {
		t.Fatalf("%s entries = %d, want exactly 1 (all: %+v)", action, len(got), auditEntries(t, AuditFilter{}))
	}
	return got[0]
}

func newAuditServer(t *testing.T) *Server {
	t.Helper()
	requireTestDB(t)
	return NewServer(NewStore(testPool), NewAuthManager(testPool), NewHub())
}

var (
	adminUser = &User{ID: "u3", Name: "Алексей Иванов", Role: RoleAdmin}
	mgrUser   = &User{ID: "u2", Name: "Мария Сидорова", Role: RoleManager}
)

func reqAs(u *User, method, path, body string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	return withUser(r, u)
}

// ── store ────────────────────────────────────────────────────────────

func TestAudit_RoundTripKeepsDetailsAndAnonymousActors(t *testing.T) {
	requireTestDB(t)
	s := NewStore(testPool)
	ctx := context.Background()
	if err := s.AddAudit(ctx, AuditEntry{ActorID: "u3", ActorName: "Алексей", ActorRole: "admin", Action: "machine.status",
		TargetType: "machine", TargetID: "m1", TargetName: "ЧПУ-01", IP: "10.0.0.1",
		Details: map[string]interface{}{"from": "running", "to": "maintenance", "n": 3}}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddAudit(ctx, AuditEntry{Action: "auth.login_failed", TargetName: "x@y.z"}); err != nil {
		t.Fatal(err)
	}

	got := auditEntries(t, AuditFilter{})
	if len(got) != 2 || got[0].Action != "auth.login_failed" {
		t.Fatalf("entries = %+v, want newest first", got)
	}
	if got[0].ActorID != "" || got[0].Details == nil {
		t.Errorf("anonymous entry = %+v, want empty actor and a non-nil details map", got[0])
	}
	d := got[1].Details
	if d["from"] != "running" || d["to"] != "maintenance" || d["n"] != float64(3) {
		t.Errorf("details = %+v", d)
	}
	if got[1].IP != "10.0.0.1" || got[1].ActorName != "Алексей" {
		t.Errorf("entry = %+v", got[1])
	}
}

func TestAudit_FiltersAndPagination(t *testing.T) {
	requireTestDB(t)
	s := NewStore(testPool)
	ctx := context.Background()
	add := func(actor, action, target string) {
		if err := s.AddAudit(ctx, AuditEntry{ActorID: actor, ActorName: actor, Action: action, TargetID: target}); err != nil {
			t.Fatal(err)
		}
	}
	add("u1", "machine.status", "m1")
	add("u2", "machine.maintenance", "m1")
	add("u2", "user.create", "u9")
	add("u3", "machinery.other", "m2") // must NOT match the "machine" category
	add("u3", "alert.acknowledge_all", "")

	count := func(f AuditFilter) int { return len(auditEntries(t, f)) }
	if n := count(AuditFilter{Action: "machine"}); n != 2 {
		t.Errorf("category machine = %d, want 2 (not machinery.*)", n)
	}
	if n := count(AuditFilter{Action: "machine.status"}); n != 1 {
		t.Errorf("exact action = %d, want 1", n)
	}
	if n := count(AuditFilter{Action: "alert.acknowledge_all"}); n != 1 {
		t.Errorf("exact action with underscore = %d, want 1", n)
	}
	if n := count(AuditFilter{ActorID: "u2"}); n != 2 {
		t.Errorf("actor u2 = %d, want 2", n)
	}
	if n := count(AuditFilter{TargetID: "m1"}); n != 2 {
		t.Errorf("target m1 = %d, want 2", n)
	}
	if n := count(AuditFilter{Action: "machine", ActorID: "u2"}); n != 1 {
		t.Errorf("combined filters = %d, want 1", n)
	}

	page, total, err := s.AuditLog(ctx, AuditFilter{Limit: 2, Offset: 3})
	if err != nil {
		t.Fatal(err)
	}
	if total != 5 || len(page) != 2 {
		t.Errorf("page = %d of total %d, want 2 of 5", len(page), total)
	}
	if _, _, err := s.AuditLog(ctx, AuditFilter{Limit: 100000}); err != nil {
		t.Fatal(err)
	}
	capped, _, _ := s.AuditLog(ctx, AuditFilter{Limit: 100000})
	if len(capped) > maxAuditLimit {
		t.Errorf("returned %d rows, the limit is capped at %d", len(capped), maxAuditLimit)
	}

	future := time.Now().Add(time.Hour)
	past := time.Now().Add(-time.Hour)
	if n := count(AuditFilter{From: &future}); n != 0 {
		t.Errorf("from the future = %d, want 0", n)
	}
	if n := count(AuditFilter{From: &past, To: &future}); n != 5 {
		t.Errorf("window around now = %d, want 5", n)
	}
}

func TestAudit_PruneRemovesOnlyOldEntries(t *testing.T) {
	requireTestDB(t)
	s := NewStore(testPool)
	_ = s.AddAudit(context.Background(), AuditEntry{Action: "fresh"})
	mustExecTest(t, testPool, `INSERT INTO audit_log (at, action) VALUES (now() - interval '400 days', 'ancient'), (now() - interval '300 days', 'old-but-kept')`)

	n, err := s.PruneAuditLog(context.Background())
	if err != nil || n != 1 {
		t.Fatalf("pruned %d (%v), want exactly the 400-day-old entry", n, err)
	}
	if got := auditEntries(t, AuditFilter{}); len(got) != 2 {
		t.Errorf("entries left = %d, want 2", len(got))
	}
}

// ── recorded by the handlers ─────────────────────────────────────────

func TestAudit_LoginRecordsActorAndIP_FailureRecordsEmailNotPassword(t *testing.T) {
	srv := newAuditServer(t)

	ok := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"email":"admin@demo.com","password":"demo"}`))
	ok.RemoteAddr = "203.0.113.7:5555"
	srv.handleLogin(httptest.NewRecorder(), ok)
	e := onlyEntry(t, ActionLogin)
	if e.ActorID != "u3" || e.TargetName != "Алексей Иванов" || e.IP != "203.0.113.7" {
		t.Errorf("login entry = %+v", e)
	}

	secret := "hunter2-secret-guess"
	bad := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"email":"admin@demo.com","password":"`+secret+`"}`))
	rec := httptest.NewRecorder()
	srv.handleLogin(rec, bad)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad login status = %d", rec.Code)
	}
	f := onlyEntry(t, ActionLoginFailed)
	if f.ActorID != "" || f.Details["email"] != "admin@demo.com" {
		t.Errorf("failed-login entry = %+v", f)
	}
	blob, _ := json.Marshal(auditEntries(t, AuditFilter{}))
	if strings.Contains(string(blob), secret) {
		t.Error("a password leaked into the audit log")
	}
}

func TestAudit_LogoutIsRecorded(t *testing.T) {
	srv := newAuditServer(t)
	req := reqAs(mgrUser, http.MethodPost, "/api/auth/logout", "")
	req.Header.Set("Authorization", "Bearer nothing")
	srv.handleLogout(httptest.NewRecorder(), req)
	if e := onlyEntry(t, ActionLogout); e.ActorID != "u2" {
		t.Errorf("logout entry = %+v", e)
	}
}

func TestAudit_MachineControlRecordsBeforeAndAfter(t *testing.T) {
	srv := newAuditServer(t)
	seedOEEMachine(t, "m1", "ЧПУ-01", 40)

	put := func(h http.HandlerFunc, path, body string) *httptest.ResponseRecorder {
		req := reqAs(mgrUser, http.MethodPut, path, body)
		req.SetPathValue("id", "m1")
		rec := httptest.NewRecorder()
		h(rec, req)
		return rec
	}
	if rec := put(srv.handleUpdateMachineStatus, "/api/machines/m1/status", `{"status":"maintenance","reason":"Замена подшипника"}`); rec.Code != 200 {
		t.Fatalf("status change = %d: %s", rec.Code, rec.Body.String())
	}
	e := onlyEntry(t, ActionMachineStatus)
	if e.ActorID != "u2" || e.TargetID != "m1" || e.TargetName != "ЧПУ-01" ||
		e.Details["from"] != "running" || e.Details["to"] != "maintenance" || e.Details["reason"] != "Замена подшипника" {
		t.Errorf("status entry = %+v", e)
	}

	if rec := put(srv.handleUpdateMaintenanceSchedule, "/api/machines/m1/maintenance-schedule", `{"nextMaintenanceAt":"2026-12-01T09:00:00Z"}`); rec.Code != 200 {
		t.Fatalf("schedule = %d", rec.Code)
	}
	m := onlyEntry(t, ActionMachineMaintenance)
	if m.Details["from"] != nil || m.Details["to"] != "2026-12-01T09:00:00Z" {
		t.Errorf("maintenance entry = %+v (from should be null the first time)", m)
	}

	if rec := put(srv.handleUpdateRatedOutput, "/api/machines/m1/rated-output", `{"ratedOutput":55}`); rec.Code != 200 {
		t.Fatalf("rated = %d", rec.Code)
	}
	r := onlyEntry(t, ActionMachineRatedOutput)
	if r.Details["from"] != float64(40) || r.Details["to"] != float64(55) {
		t.Errorf("rated entry = %+v", r)
	}
}

func TestAudit_NothingIsRecordedWhenTheActionFails(t *testing.T) {
	srv := newAuditServer(t)
	seedOEEMachine(t, "m1", "ЧПУ-01", 40)

	for name, fn := range map[string]func() int{
		"unknown machine": func() int {
			req := reqAs(mgrUser, http.MethodPut, "/x", `{"status":"offline"}`)
			req.SetPathValue("id", "nope")
			rec := httptest.NewRecorder()
			srv.handleUpdateMachineStatus(rec, req)
			return rec.Code
		},
		"invalid status": func() int {
			req := reqAs(mgrUser, http.MethodPut, "/x", `{"status":"exploded"}`)
			req.SetPathValue("id", "m1")
			rec := httptest.NewRecorder()
			srv.handleUpdateMachineStatus(rec, req)
			return rec.Code
		},
		"bad rated output": func() int {
			req := reqAs(mgrUser, http.MethodPut, "/x", `{"ratedOutput":-1}`)
			req.SetPathValue("id", "m1")
			rec := httptest.NewRecorder()
			srv.handleUpdateRatedOutput(rec, req)
			return rec.Code
		},
		"unknown scrap id": func() int {
			req := reqAs(mgrUser, http.MethodDelete, "/x", "")
			req.SetPathValue("id", "nope")
			rec := httptest.NewRecorder()
			srv.handleDeleteScrap(rec, req)
			return rec.Code
		},
		"delete own account": func() int {
			req := reqAs(adminUser, http.MethodDelete, "/x", "")
			req.SetPathValue("id", "u3")
			rec := httptest.NewRecorder()
			srv.handleDeleteUser(rec, req)
			return rec.Code
		},
	} {
		if code := fn(); code < 400 {
			t.Errorf("%s: status = %d, expected an error", name, code)
		}
	}
	if got := auditEntries(t, AuditFilter{}); len(got) != 0 {
		t.Errorf("failed actions left %d audit entries: %+v", len(got), got)
	}
}

func TestAudit_ThresholdChangeRecordsOnlyWhatChanged(t *testing.T) {
	srv := newAuditServer(t)
	mustExecTest(t, testPool, `INSERT INTO thresholds (metric, label, unit, warning_value, critical_value) VALUES ('temperature','Температура','°C',80,95)`)

	put := func(body string) {
		rec := httptest.NewRecorder()
		srv.handleUpdateThreshold(rec, reqAs(adminUser, http.MethodPut, "/api/thresholds", body))
		if rec.Code != 200 {
			t.Fatalf("threshold update = %d: %s", rec.Code, rec.Body.String())
		}
	}
	put(`{"metric":"temperature","warningValue":75,"criticalValue":95}`)
	e := onlyEntry(t, ActionThresholdUpdate)
	if e.TargetID != "temperature" || e.TargetName != "Температура" {
		t.Errorf("entry = %+v", e)
	}
	if _, has := e.Details["critical"]; has {
		t.Error("an unchanged value was recorded as a change")
	}
	w := e.Details["warning"].(map[string]interface{})
	if w["from"] != float64(80) || w["to"] != float64(75) {
		t.Errorf("warning change = %+v", w)
	}

	put(`{"metric":"temperature","warningValue":75,"criticalValue":95}`) // identical: a no-op
	if n := len(auditEntries(t, AuditFilter{Action: ActionThresholdUpdate})); n != 1 {
		t.Errorf("a no-op save was recorded: %d entries", n)
	}
}

func TestAudit_UserLifecycleNeverRecordsPasswords(t *testing.T) {
	srv := newAuditServer(t)

	create := httptest.NewRecorder()
	srv.handleCreateUser(create, reqAs(adminUser, http.MethodPost, "/api/users",
		`{"name":"Пётр","email":"Petr@Example.com","password":"initial-secret-1","role":"operator","assignedMachines":["m1"]}`))
	if create.Code != http.StatusCreated {
		t.Fatalf("create = %d: %s", create.Code, create.Body.String())
	}
	var created User
	_ = json.Unmarshal(create.Body.Bytes(), &created)
	c := onlyEntry(t, ActionUserCreate)
	if c.TargetID != created.ID || c.TargetName != "Пётр" || c.Details["email"] != "petr@example.com" || c.Details["role"] != "operator" {
		t.Errorf("create entry = %+v", c)
	}

	upd := httptest.NewRecorder()
	req := reqAs(adminUser, http.MethodPut, "/api/users/"+created.ID, `{"role":"manager","password":"changed-secret-2","name":"Пётр"}`)
	req.SetPathValue("id", created.ID)
	srv.handleUpdateUser(upd, req)
	if upd.Code != 200 {
		t.Fatalf("update = %d: %s", upd.Code, upd.Body.String())
	}
	u := onlyEntry(t, ActionUserUpdate)
	role := u.Details["role"].(map[string]interface{})
	if role["from"] != "operator" || role["to"] != "manager" {
		t.Errorf("role change = %+v", role)
	}
	if _, has := u.Details["name"]; has {
		t.Error("an unchanged name was recorded as a change")
	}
	if u.Details["password"] != "изменён" {
		t.Errorf("password note = %v, want just 'changed'", u.Details["password"])
	}

	del := httptest.NewRecorder()
	req = reqAs(adminUser, http.MethodDelete, "/api/users/"+created.ID, "")
	req.SetPathValue("id", created.ID)
	srv.handleDeleteUser(del, req)
	if del.Code != http.StatusNoContent {
		t.Fatalf("delete = %d", del.Code)
	}
	d := onlyEntry(t, ActionUserDelete)
	if d.TargetName != "Пётр" || d.Details["email"] != "petr@example.com" {
		t.Errorf("delete entry = %+v (the deleted user's details must survive in the trail)", d)
	}

	blob, _ := json.Marshal(auditEntries(t, AuditFilter{}))
	for _, secret := range []string{"initial-secret-1", "changed-secret-2", "$2a$", "$2b$"} {
		if strings.Contains(string(blob), secret) {
			t.Errorf("audit log contains %q", secret)
		}
	}
}

func TestAudit_ScrapAndAcknowledgements(t *testing.T) {
	srv := newAuditServer(t)
	op := seedAlertFixture(t, testPool) // m1+m2, alerts a1 (m1) and a2 (m2), operator on m1

	// scrap add / delete
	add := httptest.NewRecorder()
	req := withUser(httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{"count":4,"reason":"Трещина"}`)), op)
	req.SetPathValue("id", "m1")
	srv.handleAddScrap(add, req)
	if add.Code != http.StatusCreated {
		t.Fatalf("scrap add = %d: %s", add.Code, add.Body.String())
	}
	var rec ScrapRecord
	_ = json.Unmarshal(add.Body.Bytes(), &rec)
	a := onlyEntry(t, ActionScrapAdd)
	if a.TargetID != "m1" || a.Details["count"] != float64(4) || a.Details["scrapId"] != rec.ID {
		t.Errorf("scrap add entry = %+v", a)
	}
	delReq := reqAs(mgrUser, http.MethodDelete, "/x", "")
	delReq.SetPathValue("id", rec.ID)
	srv.handleDeleteScrap(httptest.NewRecorder(), delReq)
	d := onlyEntry(t, ActionScrapDelete)
	if d.TargetID != "m1" || d.TargetName != "ЧПУ-01" || d.Details["count"] != float64(4) || d.Details["reason"] != "Трещина" {
		t.Errorf("scrap delete entry = %+v (the removed record's content must be kept)", d)
	}

	// acknowledge one: logged once, not again for an already-acknowledged alert
	ack := func() {
		r := withUser(httptest.NewRequest(http.MethodPost, "/x", nil), op)
		r.SetPathValue("id", "a1")
		srv.handleAcknowledgeAlert(httptest.NewRecorder(), r)
	}
	ack()
	ack()
	e := onlyEntry(t, ActionAlertAcknowledge)
	if e.TargetID != "a1" || e.Details["machineId"] != "m1" || e.Details["metric"] != "temperature" {
		t.Errorf("ack entry = %+v", e)
	}

	// acknowledge-all: counts what it actually acknowledged; zero is not recorded
	srv.handleAcknowledgeAll(httptest.NewRecorder(), reqAs(mgrUser, http.MethodPost, "/x", ""))
	all := onlyEntry(t, ActionAlertAcknowledgeAll)
	if all.Details["count"] != float64(1) { // a2 is the only one left open
		t.Errorf("ack-all entry = %+v, want count 1", all)
	}
	srv.handleAcknowledgeAll(httptest.NewRecorder(), reqAs(mgrUser, http.MethodPost, "/x", ""))
	if n := len(auditEntries(t, AuditFilter{Action: ActionAlertAcknowledgeAll})); n != 1 {
		t.Errorf("an ack-all that changed nothing was recorded (%d entries)", n)
	}
}

func TestAudit_AFailedAuditWriteDoesNotUndoTheAction(t *testing.T) {
	srv := newAuditServer(t)
	seedOEEMachine(t, "m1", "ЧПУ-01", 40)
	mustExecTest(t, testPool, `ALTER TABLE audit_log RENAME TO audit_log_hidden`)
	defer mustExecTest(t, testPool, `ALTER TABLE audit_log_hidden RENAME TO audit_log`)

	req := reqAs(mgrUser, http.MethodPut, "/x", `{"ratedOutput":77}`)
	req.SetPathValue("id", "m1")
	rec := httptest.NewRecorder()
	srv.handleUpdateRatedOutput(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: a broken audit table must not fail the user's action", rec.Code)
	}
	m, _ := NewStore(testPool).Machine("m1")
	if m.RatedOutput != 77 {
		t.Errorf("rated output = %v, the action was lost", m.RatedOutput)
	}
}

// ── GET /api/audit ───────────────────────────────────────────────────

func TestAuditEndpoint_AdminOnly(t *testing.T) {
	srv := newAuditServer(t)
	guarded := requireRole(RoleAdmin, srv.handleAuditLog)
	for _, u := range []*User{mgrUser, {ID: "u1", Role: RoleOperator}} {
		rec := httptest.NewRecorder()
		guarded(rec, reqAs(u, http.MethodGet, "/api/audit", ""))
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s status = %d, want 403", u.Role, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	guarded(rec, reqAs(adminUser, http.MethodGet, "/api/audit", ""))
	if rec.Code != http.StatusOK {
		t.Errorf("admin status = %d, want 200", rec.Code)
	}
}

func TestAuditEndpoint_PaginationHeaderFiltersAndValidation(t *testing.T) {
	srv := newAuditServer(t)
	s := NewStore(testPool)
	for i := 0; i < 7; i++ {
		_ = s.AddAudit(context.Background(), AuditEntry{ActorID: "u2", Action: "machine.status", TargetID: "m" + strconv.Itoa(i)})
	}
	_ = s.AddAudit(context.Background(), AuditEntry{ActorID: "u3", Action: "user.create"})

	get := func(q string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		srv.handleAuditLog(rec, reqAs(adminUser, http.MethodGet, "/api/audit"+q, ""))
		return rec
	}
	rec := get("?limit=3&offset=2&action=machine")
	var got []AuditEntry
	_ = json.Unmarshal(rec.Body.Bytes(), &got)
	if rec.Header().Get("X-Total-Count") != "7" || len(got) != 3 {
		t.Errorf("total=%s page=%d, want 7 and 3", rec.Header().Get("X-Total-Count"), len(got))
	}
	for _, bad := range []string{"?action=machine%3Bdrop", "?action=Machine", "?action=a.b.c", "?from=yesterday", "?to=2026-13-45"} {
		if rec := get(bad); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", bad, rec.Code)
		}
	}
	// Hostile-looking values are only ever parameters, never SQL.
	if rec := get("?actor_id=" + "u2'%20OR%20'1'='1"); rec.Code != http.StatusOK {
		t.Errorf("odd actor_id status = %d", rec.Code)
	} else {
		var none []AuditEntry
		_ = json.Unmarshal(rec.Body.Bytes(), &none)
		if len(none) != 0 {
			t.Errorf("an injection-shaped actor_id matched %d rows", len(none))
		}
	}
}
