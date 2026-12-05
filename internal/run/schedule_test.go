package run_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/rickdaalhuizen/xot/internal/run"
	"github.com/rickdaalhuizen/xot/internal/store"
	"github.com/rickdaalhuizen/xot/internal/testkit"
)

var noon = time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

func addSchedule(t *testing.T, db *store.DB, cron, policy string, nextRun time.Time, windowMs int64, enabled int) int64 {
	t.Helper()
	res, err := db.Write.Exec(`INSERT INTO schedules (goal, cap_usd_micros, cron, time_zone, next_run_at_unix_ms,
		missed_run_policy, catch_up_window_ms, enabled) VALUES ('check the weather', 750000, ?, 'UTC', ?, ?, ?, ?)`,
		cron, nextRun.UnixMilli(), policy, windowMs, enabled)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

func tick(t *testing.T, engine *run.Engine, now time.Time) int {
	t.Helper()
	fired, err := engine.Tick(context.Background(), now)
	if err != nil {
		t.Fatalf("Tick: %v", err)
	}
	return fired
}

func TestADueScheduleStartsOneRunAndMovesToTheNextSlot(t *testing.T) {
	db, v := testkit.Open(t)
	id := addSchedule(t, db, "*/10 * * * *", "catch_up_once", noon, 3_600_000, 1)
	engine := run.New(db, v)

	if got := tick(t, engine, noon.Add(10*time.Second)); got != 1 {
		t.Fatalf("fired %d, want 1", got)
	}
	if got := tick(t, engine, noon.Add(10*time.Second)); got != 0 {
		t.Errorf("a second tick at the same time fired %d, want 0", got)
	}

	if n := value[int](t, db, `SELECT count(*) FROM tasks WHERE schedule_id = ?`, id); n != 1 {
		t.Fatalf("%d tasks for the schedule, want 1", n)
	}
	if capMicros := value[int](t, db, `SELECT cap_usd_micros FROM tasks`); capMicros != 750_000 {
		t.Errorf("task cap = %d, want the schedule's 750000", capMicros)
	}
	if body := value[string](t, db, `SELECT body FROM messages WHERE role = 'user'`); body != "check the weather" {
		t.Errorf("message = %q, want the goal", body)
	}
	if state := value[string](t, db, `SELECT state FROM runs`); state != "queued" {
		t.Errorf("run state = %q, want queued", state)
	}
	if next := value[int64](t, db, `SELECT next_run_at_unix_ms FROM schedules`); next != noon.Add(10*time.Minute).UnixMilli() {
		t.Errorf("next run = %d, want 12:10", next)
	}
}

func TestSeveralMissedSlotsInsideTheWindowFireOnce(t *testing.T) {
	db, v := testkit.Open(t)
	addSchedule(t, db, "*/10 * * * *", "catch_up_once", noon, 3_600_000, 1)
	engine := run.New(db, v)
	now := noon.Add(35 * time.Minute)

	if got := tick(t, engine, now); got != 1 {
		t.Fatalf("fired %d, want 1", got)
	}
	if got := tick(t, engine, now); got != 0 {
		t.Errorf("second tick fired %d, want 0", got)
	}
	if next := value[int64](t, db, `SELECT next_run_at_unix_ms FROM schedules`); next != noon.Add(40*time.Minute).UnixMilli() {
		t.Errorf("next run = %d, want 12:40", next)
	}
	if n := value[int](t, db, `SELECT skipped_count FROM schedules`); n != 0 {
		t.Errorf("skipped_count = %d, want 0", n)
	}
}

func TestALateScheduleLeavesASkipRecord(t *testing.T) {
	cases := []struct {
		name, policy string
		lateness     time.Duration
	}{
		{"past the catch-up window", "catch_up_once", 2 * time.Hour},
		{"skip policy, five minutes late", "skip", 5 * time.Minute},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db, v := testkit.Open(t)
			addSchedule(t, db, "0 * * * *", c.policy, noon, 3_600_000, 1)
			engine := run.New(db, v)
			now := noon.Add(c.lateness)

			if got := tick(t, engine, now); got != 0 {
				t.Fatalf("fired %d, want 0", got)
			}
			if n := value[int](t, db, `SELECT count(*) FROM tasks`); n != 0 {
				t.Errorf("%d tasks, want 0", n)
			}
			if n := value[int](t, db, `SELECT skipped_count FROM schedules`); n != 1 {
				t.Errorf("skipped_count = %d, want 1", n)
			}
			if at := value[int64](t, db, `SELECT last_skipped_at_unix_ms FROM schedules`); at != now.UnixMilli() {
				t.Errorf("last_skipped_at = %d, want %d", at, now.UnixMilli())
			}
			if next := value[int64](t, db, `SELECT next_run_at_unix_ms FROM schedules`); next <= now.UnixMilli() {
				t.Errorf("next run %d is not after now", next)
			}
		})
	}
}

func TestADisabledOrFutureScheduleDoesNotFire(t *testing.T) {
	db, v := testkit.Open(t)
	addSchedule(t, db, "0 * * * *", "catch_up_once", noon, 3_600_000, 0)
	addSchedule(t, db, "0 * * * *", "catch_up_once", noon.Add(time.Hour), 3_600_000, 1)
	engine := run.New(db, v)

	if got := tick(t, engine, noon.Add(time.Minute)); got != 0 {
		t.Errorf("fired %d, want 0", got)
	}
	if n := value[int](t, db, `SELECT count(*) FROM tasks`); n != 0 {
		t.Errorf("%d tasks, want 0", n)
	}
}

func TestRunNowQueuesTheGoalWithTheScheduleCapAndKeepsItsSlot(t *testing.T) {
	db, v := testkit.Open(t)
	id := addSchedule(t, db, "0 8 * * *", "skip", noon, 0, 1)
	engine := run.New(db, v)

	runID, err := engine.RunSchedule(context.Background(), id)
	if err != nil {
		t.Fatalf("RunSchedule: %v", err)
	}

	if state := value[string](t, db, `SELECT state FROM runs WHERE id = ?`, runID); state != "queued" {
		t.Errorf("run state = %q, want queued", state)
	}
	if n := value[int](t, db, `SELECT count(*) FROM tasks WHERE schedule_id = ?`, id); n != 1 {
		t.Errorf("%d tasks for the schedule, want 1", n)
	}
	if capMicros := value[int](t, db, `SELECT cap_usd_micros FROM tasks`); capMicros != 750_000 {
		t.Errorf("task cap = %d, want the schedule's 750000", capMicros)
	}
	if body := value[string](t, db, `SELECT body FROM messages WHERE role = 'user'`); body != "check the weather" {
		t.Errorf("message = %q, want the goal", body)
	}
	if next := value[int64](t, db, `SELECT next_run_at_unix_ms FROM schedules`); next != noon.UnixMilli() {
		t.Errorf("next run = %d, want it unchanged at %d", next, noon.UnixMilli())
	}
}

func TestRunNowRefusesAScheduleThatIsMissingOrCancelled(t *testing.T) {
	db, v := testkit.Open(t)
	cancelled := addSchedule(t, db, "0 8 * * *", "skip", noon, 0, 0)
	engine := run.New(db, v)

	for _, id := range []int64{cancelled, 99} {
		if _, err := engine.RunSchedule(context.Background(), id); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("RunSchedule(%d) = %v, want sql.ErrNoRows", id, err)
		}
	}
	if n := value[int](t, db, `SELECT count(*) FROM tasks`); n != 0 {
		t.Errorf("%d tasks, want 0", n)
	}
}

func failLastRun(t *testing.T, db *store.DB) {
	t.Helper()
	if _, err := db.Write.Exec(`UPDATE runs SET state = 'failed' WHERE id = (SELECT max(id) FROM runs)`); err != nil {
		t.Fatal(err)
	}
}

func TestAScheduleWhoseLastThreeFiresFailedPausesInsteadOfFiringAgain(t *testing.T) {
	db, v := testkit.Open(t)
	id := addSchedule(t, db, "*/10 * * * *", "skip", noon, 0, 1)
	engine := run.New(db, v)

	for i := range 3 {
		if got := tick(t, engine, noon.Add(time.Duration(i)*10*time.Minute)); got != 1 {
			t.Fatalf("fire %d: fired %d, want 1", i+1, got)
		}
		failLastRun(t, db)
	}
	if got := tick(t, engine, noon.Add(30*time.Minute)); got != 0 {
		t.Errorf("fourth slot fired %d, want 0 after three failures", got)
	}

	if value[int64](t, db, `SELECT coalesce(paused_at_unix_ms, 0) FROM schedules WHERE id = ?`, id) == 0 {
		t.Error("schedule is not paused")
	}
	if got := tick(t, engine, noon.Add(40*time.Minute)); got != 0 {
		t.Errorf("a paused schedule fired %d, want 0", got)
	}
	if n := value[int](t, db, `SELECT count(*) FROM tasks`); n != 3 {
		t.Errorf("%d tasks, want 3", n)
	}
}

func TestASuccessBetweenFailuresKeepsAScheduleActive(t *testing.T) {
	db, v := testkit.Open(t)
	id := addSchedule(t, db, "*/10 * * * *", "skip", noon, 0, 1)
	engine := run.New(db, v)

	for i, state := range []string{"failed", "failed", "succeeded", "failed"} {
		tick(t, engine, noon.Add(time.Duration(i)*10*time.Minute))
		if _, err := db.Write.Exec(`UPDATE runs SET state = ? WHERE id = (SELECT max(id) FROM runs)`, state); err != nil {
			t.Fatal(err)
		}
	}

	if got := tick(t, engine, noon.Add(40*time.Minute)); got != 1 {
		t.Errorf("fired %d, want 1: only one failure since the last success", got)
	}
	if value[int64](t, db, `SELECT coalesce(paused_at_unix_ms, 0) FROM schedules WHERE id = ?`, id) != 0 {
		t.Error("schedule is paused")
	}
}

func TestOtherFailureStatesDoNotPauseASchedule(t *testing.T) {
	for _, state := range []string{"budget_exceeded", "interrupted", "expired", "cancelled"} {
		t.Run(state, func(t *testing.T) {
			db, v := testkit.Open(t)
			addSchedule(t, db, "*/10 * * * *", "skip", noon, 0, 1)
			engine := run.New(db, v)
			for i := range 3 {
				tick(t, engine, noon.Add(time.Duration(i)*10*time.Minute))
				if _, err := db.Write.Exec(`UPDATE runs SET state = ? WHERE id = (SELECT max(id) FROM runs)`, state); err != nil {
					t.Fatal(err)
				}
			}
			if got := tick(t, engine, noon.Add(30*time.Minute)); got != 1 {
				t.Errorf("fired %d, want 1 after three %s runs", got, state)
			}
		})
	}
}

func TestResumeRestartsTheFailureCount(t *testing.T) {
	db, v := testkit.Open(t)
	id := addSchedule(t, db, "*/10 * * * *", "skip", noon, 0, 1)
	engine := run.New(db, v)
	for i := range 3 {
		tick(t, engine, noon.Add(time.Duration(i)*10*time.Minute))
		failLastRun(t, db)
	}
	tick(t, engine, noon.Add(30*time.Minute))

	resumedAt := noon.Add(35 * time.Minute)
	if err := engine.ResumeSchedule(context.Background(), id, resumedAt); err != nil {
		t.Fatal(err)
	}

	if got := tick(t, engine, noon.Add(40*time.Minute)); got != 1 {
		t.Errorf("fired %d after resume, want 1", got)
	}
	if err := engine.ResumeSchedule(context.Background(), id, resumedAt); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("resuming an active schedule = %v, want sql.ErrNoRows", err)
	}
}

type pageSource struct {
	text string
	err  error
}

type notices struct {
	sent []string
	err  error
}

func watcherEngine(t *testing.T, page *pageSource, sent *notices) (*run.Engine, *store.DB, int64) {
	t.Helper()
	db, v := testkit.Open(t)
	id := addSchedule(t, db, "*/30 * * * *", "catch_up_once", noon, 3_600_000, 1)
	if _, err := db.Write.Exec(`UPDATE schedules SET watch_url = 'https://example.com/price' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	engine := run.New(db, v)
	engine.PageText = func(context.Context, string) (string, error) { return page.text, page.err }
	engine.Notify = func(_ context.Context, text string) error {
		if sent.err != nil {
			return sent.err
		}
		sent.sent = append(sent.sent, text)
		return nil
	}
	return engine, db, id
}

func TestAWatcherNeverStartsARunOrATask(t *testing.T) {
	page, sent := &pageSource{text: "price 10"}, &notices{}
	engine, db, _ := watcherEngine(t, page, sent)

	tick(t, engine, noon)

	if n := value[int](t, db, `SELECT count(*) FROM tasks`); n != 0 {
		t.Errorf("%d tasks after a watcher fired, want 0", n)
	}
}

func TestTheFirstFetchIsABaselineAndSendsNothing(t *testing.T) {
	page, sent := &pageSource{text: "price 10"}, &notices{}
	engine, db, _ := watcherEngine(t, page, sent)

	tick(t, engine, noon)

	if len(sent.sent) != 0 {
		t.Errorf("sent %d notices on the baseline fetch, want 0", len(sent.sent))
	}
	if hash := value[string](t, db, `SELECT COALESCE(watch_hash, '') FROM schedules`); hash == "" {
		t.Error("the baseline hash was not stored")
	}
}

func TestOnlyAChangedPageSendsOneNoticeNamingTheURL(t *testing.T) {
	page, sent := &pageSource{text: "price 10"}, &notices{}
	engine, _, _ := watcherEngine(t, page, sent)
	tick(t, engine, noon)

	tick(t, engine, noon.Add(30*time.Minute))
	if len(sent.sent) != 0 {
		t.Fatalf("an unchanged page sent %d notices, want 0", len(sent.sent))
	}

	page.text = "price 12"
	tick(t, engine, noon.Add(60*time.Minute))
	if len(sent.sent) != 1 || !strings.Contains(sent.sent[0], "https://example.com/price") {
		t.Fatalf("notices = %q, want one naming the URL", sent.sent)
	}

	tick(t, engine, noon.Add(90*time.Minute))
	if len(sent.sent) != 1 {
		t.Errorf("the same new page sent %d notices in total, want 1", len(sent.sent))
	}
}

func TestAFailedNoticeKeepsTheOldHashSoTheNextFireRetries(t *testing.T) {
	page, sent := &pageSource{text: "price 10"}, &notices{}
	engine, _, _ := watcherEngine(t, page, sent)
	tick(t, engine, noon)

	page.text = "price 12"
	sent.err = errors.New("telegram is down")
	tick(t, engine, noon.Add(30*time.Minute))
	sent.err = nil
	tick(t, engine, noon.Add(60*time.Minute))

	if len(sent.sent) != 1 {
		t.Errorf("sent %d notices after the retry, want 1", len(sent.sent))
	}
}

func TestAFailedFetchChangesNothing(t *testing.T) {
	page, sent := &pageSource{text: "price 10"}, &notices{}
	engine, db, _ := watcherEngine(t, page, sent)
	tick(t, engine, noon)
	before := value[string](t, db, `SELECT watch_hash FROM schedules`)

	page.err = errors.New("blocked address")
	tick(t, engine, noon.Add(30*time.Minute))

	if after := value[string](t, db, `SELECT watch_hash FROM schedules`); after != before {
		t.Errorf("hash changed after a failed fetch: %q to %q", before, after)
	}
	if len(sent.sent) != 0 {
		t.Errorf("sent %d notices after a failed fetch, want 0", len(sent.sent))
	}
}
