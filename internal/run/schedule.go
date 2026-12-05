package run

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"log"
	"time"

	"github.com/rickdaalhuizen/xot/internal/sched"
)

// The tick runs every few seconds, so a slot under a minute late is still on time.
const onTimeSlackMs = 60_000

const pauseAfterFailures = 3

type dueSchedule struct {
	id, capMicros, nextRunMs, windowMs int64
	goal, cron, zone, policy           string
	watchURL, watchHash                string
}

// Tick starts a run for every due schedule and moves it to its next slot, in one transaction per schedule.
// A slot later than its catch-up window leaves a skip record instead of a run.
func (e *Engine) Tick(ctx context.Context, now time.Time) (int, error) {
	rows, err := e.db.Read.QueryContext(ctx, `SELECT id, goal, cap_usd_micros, cron, time_zone, next_run_at_unix_ms,
		missed_run_policy, catch_up_window_ms, COALESCE(watch_url, ''), COALESCE(watch_hash, '') FROM schedules WHERE enabled = 1 AND paused_at_unix_ms IS NULL AND next_run_at_unix_ms <= ? ORDER BY id`, now.UnixMilli())
	if err != nil {
		return 0, err
	}
	var due []dueSchedule
	for rows.Next() {
		var s dueSchedule
		if err := rows.Scan(&s.id, &s.goal, &s.capMicros, &s.cron, &s.zone, &s.nextRunMs, &s.policy, &s.windowMs, &s.watchURL, &s.watchHash); err != nil {
			rows.Close()
			return 0, err
		}
		due = append(due, s)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}

	fired := 0
	for _, s := range due {
		ran, err := e.fire(ctx, s, now)
		if err != nil {
			return fired, fmt.Errorf("schedule %d: %w", s.id, err)
		}
		if ran {
			fired++
		}
	}
	if fired > 0 {
		e.wakeUp()
	}
	return fired, nil
}

// RunSchedule queues one run of an enabled schedule now. Its next slot and skip count stay as they are.
func (e *Engine) RunSchedule(ctx context.Context, id int64) (int64, error) {
	var runID int64
	err := e.db.Tx(ctx, func(tx *sql.Tx) error {
		var goal string
		var capMicros int64
		if err := tx.QueryRowContext(ctx, `SELECT goal, cap_usd_micros FROM schedules WHERE id = ? AND enabled = 1`, id).
			Scan(&goal, &capMicros); err != nil {
			return err
		}
		var err error
		runID, err = enqueue(ctx, tx, id, goal, capMicros, time.Now().UnixMilli())
		return err
	})
	if err != nil {
		return 0, err
	}
	e.wakeUp()
	return runID, nil
}

// ResumeSchedule clears the pause of a schedule and restarts its failure count.
// It returns sql.ErrNoRows when the schedule is not paused.
func (e *Engine) ResumeSchedule(ctx context.Context, id int64, now time.Time) error {
	return e.db.Tx(ctx, func(tx *sql.Tx) error {
		var cron, zoneName string
		if err := tx.QueryRowContext(ctx, `SELECT cron, time_zone FROM schedules WHERE id = ? AND paused_at_unix_ms IS NOT NULL`, id).
			Scan(&cron, &zoneName); err != nil {
			return err
		}
		spec, err := sched.Parse(cron)
		if err != nil {
			return err
		}
		zone, err := time.LoadLocation(zoneName)
		if err != nil {
			return err
		}
		next, more := spec.Next(now, zone)
		enabled := 0
		if more {
			enabled = 1
		}
		_, err = tx.ExecContext(ctx, `UPDATE schedules SET paused_at_unix_ms = NULL, failure_count_from_unix_ms = ?,
			next_run_at_unix_ms = ?, enabled = ? WHERE id = ?`, now.UnixMilli(), next.UnixMilli(), enabled, id)
		return err
	})
}

func (e *Engine) fire(ctx context.Context, s dueSchedule, now time.Time) (bool, error) {
	spec, err := sched.Parse(s.cron)
	if err != nil {
		return false, err
	}
	zone, err := time.LoadLocation(s.zone)
	if err != nil {
		return false, err
	}
	allowedMs := int64(onTimeSlackMs)
	if s.policy == "catch_up_once" {
		allowedMs = max(allowedMs, s.windowMs)
	}
	nowMs := now.UnixMilli()
	onTime := nowMs-s.nextRunMs <= allowedMs

	next, more := spec.Next(now, zone)
	enabled := 0
	if more {
		enabled = 1
	}

	var fired, watch bool
	err = e.db.Tx(ctx, func(tx *sql.Tx) error {
		advanced, err := tx.ExecContext(ctx, `UPDATE schedules SET next_run_at_unix_ms = ?, enabled = ?
			WHERE id = ? AND enabled = 1 AND next_run_at_unix_ms = ?`, next.UnixMilli(), enabled, s.id, s.nextRunMs)
		if err != nil {
			return err
		}
		changed, err := advanced.RowsAffected()
		if err != nil || changed == 0 {
			return err
		}
		if !onTime {
			_, err := tx.ExecContext(ctx, `UPDATE schedules SET skipped_count = skipped_count + 1, last_skipped_at_unix_ms = ?
				WHERE id = ?`, nowMs, s.id)
			return err
		}
		var failed int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM (
			SELECT r.state FROM runs r JOIN tasks t ON t.id = r.task_id
			WHERE t.schedule_id = ? AND r.created_at_unix_ms > (SELECT failure_count_from_unix_ms FROM schedules WHERE id = ?)
			ORDER BY r.id DESC LIMIT ?) WHERE state = 'failed'`, s.id, s.id, pauseAfterFailures).Scan(&failed); err != nil {
			return err
		}
		if failed == pauseAfterFailures {
			_, err := tx.ExecContext(ctx, `UPDATE schedules SET paused_at_unix_ms = ? WHERE id = ?`, nowMs, s.id)
			return err
		}
		if s.watchURL != "" {
			watch = true
			return nil
		}
		if _, err := enqueue(ctx, tx, s.id, s.goal, s.capMicros, nowMs); err != nil {
			return err
		}
		fired = true
		return nil
	})
	if err == nil && watch {
		e.watch(ctx, s)
	}
	return fired, err
}

// A failed fetch or notice is logged and leaves the stored hash alone, so the next fire compares against the last page the owner was told about.
func (e *Engine) watch(ctx context.Context, s dueSchedule) {
	text, err := e.PageText(ctx, s.watchURL)
	if err != nil {
		log.Printf("watch %d: %v", s.id, err)
		return
	}
	sum := sha256.Sum256([]byte(text))
	hash := hex.EncodeToString(sum[:])
	if hash == s.watchHash {
		return
	}
	if s.watchHash != "" {
		if err := e.Notify(ctx, "The page changed: "+s.watchURL); err != nil {
			log.Printf("watch %d: %v", s.id, err)
			return
		}
	}
	if _, err := e.db.Write.ExecContext(ctx, `UPDATE schedules SET watch_hash = ? WHERE id = ?`, hash, s.id); err != nil {
		log.Printf("watch %d: %v", s.id, err)
	}
}
