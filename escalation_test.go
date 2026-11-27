package main

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

var escNow = time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

func insertAlertAt(t *testing.T, id, severity string, acknowledged bool, age time.Duration) {
	t.Helper()
	mustExecTest(t, testPool, `INSERT INTO alerts
		(id, machine_id, machine_name, type, severity, message, metric_name, current_value, threshold_value, timestamp, acknowledged)
		VALUES ($1, 'm1', 'ЧПУ-01', 'threshold_exceeded', $2, 'ЧПУ-01: Температура превысила критический порог (96.0 °C)', 'temperature', 96, 95, $3, $4)`,
		id, severity, escNow.Add(-age), acknowledged)
}

func escalationStore(t *testing.T) (*Store, *fakeNotifier) {
	t.Helper()
	requireTestDB(t)
	seedOEEMachine(t, "m1", "ЧПУ-01", 40)
	s := NewStore(testPool)
	fake := &fakeNotifier{}
	s.SetNotifier(fake)
	return s, fake
}

func escalate(t *testing.T, s *Store, at time.Time) int {
	t.Helper()
	n, err := s.EscalateAlerts(context.Background(), at)
	if err != nil {
		t.Fatalf("EscalateAlerts: %v", err)
	}
	return n
}

func TestEscalation_ResendsAnUnacknowledgedCriticalAfterTheDelayOnlyOnce(t *testing.T) {
	s, fake := escalationStore(t)
	insertAlertAt(t, "a1", "critical", false, 16*time.Minute)

	if n := escalate(t, s, escNow); n != 1 {
		t.Fatalf("escalated %d, want 1", n)
	}
	got := fake.all()
	if len(got) != 1 {
		t.Fatalf("notified %d times, want 1", len(got))
	}
	for _, want := range []string{"НЕ ПОДТВЕРЖДЕНО уже 16 мин", "повтор 1 из 3", "ЧПУ-01", "96.0"} {
		if !strings.Contains(got[0].Message, want) {
			t.Errorf("message %q is missing %q", got[0].Message, want)
		}
	}
	if got[0].Severity != SeverityCritical || got[0].ID != "a1" {
		t.Errorf("escalated alert = %+v", got[0])
	}

	if n := escalate(t, s, escNow.Add(time.Minute)); n != 0 {
		t.Errorf("a second check a minute later escalated %d again, want 0", n)
	}
}

func TestEscalation_NotBeforeTheDelay(t *testing.T) {
	s, fake := escalationStore(t)
	insertAlertAt(t, "young", "critical", false, 14*time.Minute+59*time.Second)
	if n := escalate(t, s, escNow); n != 0 || len(fake.all()) != 0 {
		t.Errorf("escalated an alert that is not yet 15 minutes old (n=%d)", n)
	}
	if n := escalate(t, s, escNow.Add(2*time.Second)); n != 1 {
		t.Errorf("at 15 minutes it should escalate, got %d", n)
	}
}

func TestEscalation_OnlyUnacknowledgedCriticalAlerts(t *testing.T) {
	s, fake := escalationStore(t)
	insertAlertAt(t, "acked", "critical", true, time.Hour)
	insertAlertAt(t, "warning", "warning", false, time.Hour)
	insertAlertAt(t, "info", "info", false, time.Hour)

	if n := escalate(t, s, escNow); n != 0 || len(fake.all()) != 0 {
		t.Errorf("escalated %d alerts that are acknowledged or not critical", n)
	}
}

func TestEscalation_RepeatsHourlyUpToTheMaximumThenStops(t *testing.T) {
	s, fake := escalationStore(t)
	insertAlertAt(t, "a1", "critical", false, 20*time.Minute)
	// The alert is created at escNow-20m; checks happen at these offsets from escNow.
	steps := []struct {
		at   time.Duration
		want int
	}{
		{0, 1},                // 20 min old: first re-send
		{30 * time.Minute, 0}, // too soon for the next
		{61 * time.Minute, 1}, // an hour after the first: second
		{100 * time.Minute, 0},
		{122 * time.Minute, 1}, // third
		{300 * time.Minute, 0}, // maximum reached: never again
	}
	for _, st := range steps {
		if n := escalate(t, s, escNow.Add(st.at)); n != st.want {
			t.Errorf("at +%v escalated %d, want %d", st.at, n, st.want)
		}
	}
	if n := len(fake.all()); n != 3 {
		t.Fatalf("total re-sends = %d, want exactly 3", n)
	}
	last := fake.all()[2].Message
	if !strings.Contains(last, "повтор 3 из 3") {
		t.Errorf("last message = %q", last)
	}
}

func TestEscalation_AcknowledgingStopsTheChain(t *testing.T) {
	s, fake := escalationStore(t)
	insertAlertAt(t, "a1", "critical", false, 20*time.Minute)
	escalate(t, s, escNow)
	mustExecTest(t, testPool, `UPDATE alerts SET acknowledged=true WHERE id='a1'`)

	if n := escalate(t, s, escNow.Add(2*time.Hour)); n != 0 {
		t.Errorf("escalated %d after the alert was acknowledged", n)
	}
	if len(fake.all()) != 1 {
		t.Errorf("notifications = %d, want just the first re-send", len(fake.all()))
	}
}

func TestEscalation_SkipsStoppedMachinesAndStaleAlerts(t *testing.T) {
	s, fake := escalationStore(t)
	insertAlertAt(t, "stale", "critical", false, 25*time.Hour)
	insertAlertAt(t, "handled", "critical", false, time.Hour)
	mustExecTest(t, testPool, `UPDATE machines SET status='maintenance' WHERE id='m1'`)

	if n := escalate(t, s, escNow); n != 0 || len(fake.all()) != 0 {
		t.Errorf("escalated %d: a machine in maintenance counts as handled", n)
	}
	mustExecTest(t, testPool, `UPDATE machines SET status='running' WHERE id='m1'`)
	escalate(t, s, escNow)
	for _, a := range fake.all() {
		if a.ID == "stale" {
			t.Error("a 25-hour-old alert was replayed")
		}
	}
	if len(fake.all()) != 1 || fake.all()[0].ID != "handled" {
		t.Errorf("notified %+v, want only the 1-hour-old alert once the machine runs again", fake.all())
	}
}

func TestEscalation_DisabledByConfig(t *testing.T) {
	s, fake := escalationStore(t)
	s.SetEscalation(escalationConfig{after: 0, repeat: time.Hour, max: 3})
	insertAlertAt(t, "a1", "critical", false, 5*time.Hour)
	if n := escalate(t, s, escNow); n != 0 || len(fake.all()) != 0 {
		t.Errorf("escalated %d with escalation disabled", n)
	}
}

func TestEscalation_DoesNothingAndUsesNoResendsWhenTelegramIsNotConfigured(t *testing.T) {
	requireTestDB(t)
	seedOEEMachine(t, "m1", "ЧПУ-01", 40)
	insertAlertAt(t, "a1", "critical", false, 30*time.Minute)
	s := NewStore(testPool)
	s.SetNotifier(&TelegramNotifier{queue: make(chan Alert, 4)}) // no token / chat: disabled

	if n := escalate(t, s, escNow); n != 0 {
		t.Fatalf("escalated %d with Telegram off", n)
	}
	var count int
	_ = testPool.QueryRow(context.Background(), `SELECT escalation_count FROM alerts WHERE id='a1'`).Scan(&count)
	if count != 0 {
		t.Errorf("escalation_count = %d, the re-sends were used up while nothing could be sent", count)
	}
}

// Two server instances (or overlapping runs) must not both send the same re-send.
func TestEscalation_ConcurrentRunsSendEachResendOnce(t *testing.T) {
	s, fake := escalationStore(t)
	for i := 0; i < 5; i++ {
		insertAlertAt(t, "a"+string(rune('1'+i)), "critical", false, 20*time.Minute)
	}

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = s.EscalateAlerts(context.Background(), escNow)
		}()
	}
	wg.Wait()

	if n := len(fake.all()); n != 5 {
		t.Errorf("sent %d messages for 5 alerts across 6 concurrent runs, want exactly 5", n)
	}
}

func TestEscalationFromEnv(t *testing.T) {
	t.Setenv("ALERT_ESCALATION_MINUTES", "")
	if c := escalationFromEnv(); c.after != 15*time.Minute {
		t.Errorf("default = %v, want 15m", c.after)
	}
	t.Setenv("ALERT_ESCALATION_MINUTES", "5")
	if c := escalationFromEnv(); c.after != 5*time.Minute {
		t.Errorf("5 -> %v", c.after)
	}
	t.Setenv("ALERT_ESCALATION_MINUTES", "0")
	if c := escalationFromEnv(); c.after != 0 {
		t.Errorf("0 should switch it off, got %v", c.after)
	}
	for _, bad := range []string{"-3", "abc", "99999"} {
		t.Setenv("ALERT_ESCALATION_MINUTES", bad)
		if c := escalationFromEnv(); c.after != 15*time.Minute {
			t.Errorf("%q -> %v, an invalid value must keep the safe default, not disable it", bad, c.after)
		}
	}
}

func TestTelegramStatus_ReportsTheEscalationDelay(t *testing.T) {
	requireTestDB(t)
	srv := NewServer(NewStore(testPool), NewAuthManager(testPool), NewHub())
	srv.store.SetEscalation(escalationConfig{after: 20 * time.Minute, repeat: time.Hour, max: 3})
	if got := srv.telegramStatus().EscalationMinutes; got != 20 {
		t.Errorf("escalationMinutes = %d, want 20", got)
	}
}

// Deterministic version of the multi-instance case: another instance is
// part-way through claiming one alert (its row is locked). This run must
// skip that row and carry on with the rest — blocking on it would stall
// every escalation behind a slow neighbour, and waiting then re-claiming
// would send it twice.
func TestEscalation_SkipsAnAlertAnotherInstanceIsClaiming(t *testing.T) {
	s, fake := escalationStore(t)
	insertAlertAt(t, "locked", "critical", false, 20*time.Minute)
	insertAlertAt(t, "free", "critical", false, 20*time.Minute)

	ctx := context.Background()
	other, err := testPool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Rollback(ctx)
	if _, err := other.Exec(ctx, `SELECT id FROM alerts WHERE id='locked' FOR UPDATE`); err != nil {
		t.Fatal(err)
	}

	runCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	done := make(chan struct{})
	var n int
	var runErr error
	go func() {
		n, runErr = s.EscalateAlerts(runCtx, escNow)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("EscalateAlerts blocked on a row another instance holds")
	}
	if runErr != nil || n != 1 {
		t.Fatalf("escalated %d (%v), want just the unlocked alert", n, runErr)
	}
	if got := fake.all(); len(got) != 1 || got[0].ID != "free" {
		t.Errorf("sent %+v, want only 'free'", got)
	}
}
