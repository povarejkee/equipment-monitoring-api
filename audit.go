package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ── audit log ────────────────────────────────────────────────────────
//
// Records who changed what: machine control, thresholds, users, scrap,
// alert acknowledgements and sign-ins. Entries are written AFTER the action
// succeeds and best-effort — if the audit write itself fails the user's
// action is not undone, the failure is logged instead. Secrets are never
// recorded: a password change is noted as "changed", not its value.

const (
	ActionLogin               = "auth.login"
	ActionLoginFailed         = "auth.login_failed"
	ActionLogout              = "auth.logout"
	ActionMachineStatus       = "machine.status"
	ActionMachineMaintenance  = "machine.maintenance"
	ActionMachineRatedOutput  = "machine.rated_output"
	ActionThresholdUpdate     = "threshold.update"
	ActionUserCreate          = "user.create"
	ActionUserUpdate          = "user.update"
	ActionUserDelete          = "user.delete"
	ActionScrapAdd            = "scrap.add"
	ActionScrapDelete         = "scrap.delete"
	ActionAlertAcknowledge    = "alert.acknowledge"
	ActionAlertAcknowledgeAll = "alert.acknowledge_all"
)

// auditRetention is how long entries are kept.
const auditRetention = 365 * 24 * time.Hour

type AuditEntry struct {
	ID         int64                  `json:"id"`
	At         time.Time              `json:"at"`
	ActorID    string                 `json:"actorId,omitempty"`
	ActorName  string                 `json:"actorName"`
	ActorRole  string                 `json:"actorRole"`
	Action     string                 `json:"action"`
	TargetType string                 `json:"targetType"`
	TargetID   string                 `json:"targetId"`
	TargetName string                 `json:"targetName"`
	Details    map[string]interface{} `json:"details"`
	IP         string                 `json:"ip"`
}

func (s *Store) AddAudit(ctx context.Context, e AuditEntry) error {
	details, err := json.Marshal(e.Details)
	if err != nil || e.Details == nil {
		details = []byte("{}")
	}
	_, err = s.pool.Exec(ctx, `INSERT INTO audit_log
		(actor_id, actor_name, actor_role, action, target_type, target_id, target_name, details, ip)
		VALUES (NULLIF($1,''), $2, $3, $4, $5, $6, $7, $8::jsonb, $9)`,
		e.ActorID, e.ActorName, e.ActorRole, e.Action, e.TargetType, e.TargetID, e.TargetName, string(details), e.IP)
	if err != nil {
		return fmt.Errorf("add audit entry: %w", err)
	}
	return nil
}

type AuditFilter struct {
	// Action is an exact action ("machine.status") or a category
	// ("machine", matching "machine.*").
	Action   string
	ActorID  string
	TargetID string
	From, To *time.Time
	Limit    int
	Offset   int
}

const (
	defaultAuditLimit = 50
	maxAuditLimit     = 200
)

var auditActionPattern = regexp.MustCompile(`^[a-z_]+(\.[a-z_]+)?$`)

// AuditLog returns entries newest first plus the total number matching the
// filter before pagination.
func (s *Store) AuditLog(ctx context.Context, f AuditFilter) ([]AuditEntry, int, error) {
	where := " WHERE 1=1"
	var args []interface{}
	add := func(cond string, v interface{}) {
		args = append(args, v)
		where += strings.ReplaceAll(cond, "?", "$"+strconv.Itoa(len(args)))
	}
	if f.Action != "" {
		// Exact action, or every action in the category ("machine" matches
		// "machine.status"). No LIKE: '_' in action names is a wildcard there.
		add(" AND (action = ? OR left(action, length(?) + 1) = ? || '.')", f.Action)
	}
	if f.ActorID != "" {
		add(" AND actor_id = ?", f.ActorID)
	}
	if f.TargetID != "" {
		add(" AND target_id = ?", f.TargetID)
	}
	if f.From != nil {
		add(" AND at >= ?", *f.From)
	}
	if f.To != nil {
		add(" AND at < ?", *f.To)
	}

	var total int
	if err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM audit_log`+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count audit log: %w", err)
	}

	limit := f.Limit
	if limit <= 0 {
		limit = defaultAuditLimit
	}
	if limit > maxAuditLimit {
		limit = maxAuditLimit
	}
	args = append(args, limit, f.Offset)
	rows, err := s.pool.Query(ctx, `SELECT id, at, COALESCE(actor_id,''), actor_name, actor_role, action,
		target_type, target_id, target_name, details, ip
		FROM audit_log`+where+fmt.Sprintf(" ORDER BY at DESC, id DESC LIMIT $%d OFFSET $%d", len(args)-1, len(args)), args...)
	if err != nil {
		return nil, 0, fmt.Errorf("query audit log: %w", err)
	}
	defer rows.Close()

	out := make([]AuditEntry, 0)
	for rows.Next() {
		var e AuditEntry
		var raw []byte
		if err := rows.Scan(&e.ID, &e.At, &e.ActorID, &e.ActorName, &e.ActorRole, &e.Action,
			&e.TargetType, &e.TargetID, &e.TargetName, &raw, &e.IP); err != nil {
			return nil, 0, fmt.Errorf("scan audit entry: %w", err)
		}
		if err := json.Unmarshal(raw, &e.Details); err != nil || e.Details == nil {
			e.Details = map[string]interface{}{}
		}
		out = append(out, e)
	}
	return out, total, rows.Err()
}

// PruneAuditLog deletes entries older than the retention period.
func (s *Store) PruneAuditLog(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM audit_log WHERE at < $1`, time.Now().Add(-auditRetention))
	if err != nil {
		return 0, fmt.Errorf("prune audit log: %w", err)
	}
	return tag.RowsAffected(), nil
}

// ── recording from handlers ──────────────────────────────────────────

// audit records an action by the signed-in user of r.
func (s *Server) audit(r *http.Request, action, targetType, targetID, targetName string, details map[string]interface{}) {
	s.auditAs(r, userFromContext(r), action, targetType, targetID, targetName, details)
}

// auditAs records an action by an explicit actor (e.g. at sign-in, before the
// user is in the request context). A nil actor is recorded as anonymous.
func (s *Server) auditAs(r *http.Request, actor *User, action, targetType, targetID, targetName string, details map[string]interface{}) {
	e := AuditEntry{
		Action: action, TargetType: targetType, TargetID: targetID, TargetName: targetName,
		Details: details, IP: clientIP(r),
	}
	if actor != nil {
		e.ActorID, e.ActorName, e.ActorRole = actor.ID, actor.Name, string(actor.Role)
	}
	// Detached from the request: the response may already be written.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.store.AddAudit(ctx, e); err != nil {
		logger.Error("audit write failed", "action", action, "target", targetID, "error", err)
	}
}

// change records a field's before/after in a details map, skipping no-ops.
func change(details map[string]interface{}, field string, from, to interface{}) {
	if fmt.Sprint(from) == fmt.Sprint(to) {
		return
	}
	details[field] = map[string]interface{}{"from": from, "to": to}
}

func timePtrString(t *time.Time) interface{} {
	if t == nil {
		return nil
	}
	return t.UTC().Format(time.RFC3339)
}

// ── GET /api/audit (admin) ───────────────────────────────────────────

func (s *Server) handleAuditLog(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := AuditFilter{ActorID: q.Get("actor_id"), TargetID: q.Get("target_id")}
	if v := q.Get("action"); v != "" {
		if !auditActionPattern.MatchString(v) {
			writeError(w, http.StatusBadRequest, "Некорректное действие")
			return
		}
		f.Action = v
	}
	if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			f.Limit = n
		}
	}
	if v := q.Get("offset"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			f.Offset = n
		}
	}
	for key, dst := range map[string]**time.Time{"from": &f.From, "to": &f.To} {
		if v := q.Get(key); v != "" {
			t, err := time.Parse(time.RFC3339, v)
			if err != nil {
				writeError(w, http.StatusBadRequest, "Даты должны быть в формате RFC3339")
				return
			}
			*dst = &t
		}
	}
	entries, total, err := s.store.AuditLog(r.Context(), f)
	if err != nil {
		writeDBError(w, "list audit log", err)
		return
	}
	w.Header().Set("X-Total-Count", strconv.Itoa(total))
	writeJSON(w, http.StatusOK, entries)
}
