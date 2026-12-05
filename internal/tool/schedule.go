package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/rickdaalhuizen/xot/internal/sched"
	"github.com/rickdaalhuizen/xot/internal/store"
)

const catchUpWindowMs = 60 * 60 * 1000

const minScheduleInterval = 15 * time.Minute

func ScheduleCreate(db *store.DB) Tool {
	return Tool{
		Name: "schedule_create",
		Description: "Creates a recurring task. The goal runs as a new task on every cron match, with its own cost cap. " +
			"A run missed by up to an hour is made up once, a longer miss is skipped and counted. " +
			"The interval between runs is at least 15 minutes. After 3 failed runs in a row the schedule pauses until the owner resumes it. " +
				"With watch_url the schedule starts no run: it fetches the page on every match and sends a Telegram message when the text changed.",
		Schema: json.RawMessage(`{"type":"object","properties":{"goal":{"type":"string"},` +
			`"cron":{"type":"string","description":"five fields: minute hour day-of-month month day-of-week"},` +
			`"time_zone":{"type":"string","description":"IANA name, for example Europe/Brussels"},` +
				`"watch_url":{"type":"string","description":"http or https page to watch for changes"}},"required":["goal","cron","time_zone"]}`),
		Effect: SideEffecting,
		Run: func(ctx context.Context, args json.RawMessage) (string, error) {
			var in struct {
				Goal, Cron string
				TimeZone   string `json:"time_zone"`
				WatchURL   string `json:"watch_url"`
			}
			if err := json.Unmarshal(args, &in); err != nil {
				return refused("the arguments do not match the schema")
			}
			in.Goal = strings.TrimSpace(in.Goal)
			if in.Goal == "" {
				return refused("the goal is empty")
			}
			if in.WatchURL != "" {
				if u, err := url.Parse(in.WatchURL); err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
					return refused("watch_url must be an http or https URL")
				}
			}
			spec, err := sched.Parse(in.Cron)
			if err != nil {
				return refused("%v", err)
			}
			zone, err := time.LoadLocation(in.TimeZone)
			if err != nil || in.TimeZone == "" || in.TimeZone == "Local" {
				return refused("%q is not an IANA time zone", in.TimeZone)
			}
			first, ok := spec.Next(time.Now(), zone)
			if !ok {
				return refused("the cron expression never matches")
			}
			for at, horizon := first, first.AddDate(1, 0, 0); at.Before(horizon); {
				next, ok := spec.Next(at, zone)
				if !ok {
					break
				}
				if next.Sub(at) < minScheduleInterval {
					return refused("the cron expression fires more often than every %d minutes", int(minScheduleInterval.Minutes()))
				}
				at = next
			}
			capMicros, err := db.USDMicros(ctx, "task_cap_usd")
			if err != nil {
				return "", err
			}
			var id int64
			err = db.Write.QueryRowContext(ctx, `INSERT INTO schedules (goal, cap_usd_micros, cron, time_zone, next_run_at_unix_ms,
				missed_run_policy, catch_up_window_ms, enabled, watch_url) VALUES (?, ?, ?, ?, ?, 'catch_up_once', ?, 1, NULLIF(?, '')) RETURNING id`,
				in.Goal, capMicros, in.Cron, in.TimeZone, first.UnixMilli(), catchUpWindowMs, in.WatchURL).Scan(&id)
			if err != nil {
				return "", err
			}
			return fmt.Sprintf("schedule %d created, first run %s", id, first.In(zone).Format(time.RFC3339)), nil
		},
	}
}

func ScheduleList(db *store.DB) Tool {
	return Tool{
		Name:        "schedule_list",
		Description: "Lists the active schedules as a JSON array with their ids, next run, skipped runs and whether they are paused (after 3 failed runs).",
		Schema:      json.RawMessage(`{"type":"object","properties":{}}`),
		Effect:      ReadOnly,
		Run: func(ctx context.Context, _ json.RawMessage) (string, error) {
			rows, err := db.Read.QueryContext(ctx, `SELECT id, goal, cron, time_zone, next_run_at_unix_ms, skipped_count, paused_at_unix_ms IS NOT NULL
				FROM schedules WHERE enabled = 1 ORDER BY id`)
			if err != nil {
				return "", err
			}
			defer rows.Close()
			type listed struct {
				ID       int64  `json:"id"`
				Goal     string `json:"goal"`
				Cron     string `json:"cron"`
				TimeZone string `json:"time_zone"`
				NextRun  string `json:"next_run"`
				Skipped  int64  `json:"skipped"`
				Paused   bool   `json:"paused"`
			}
			list := []listed{}
			for rows.Next() {
				var s listed
				var nextMs int64
				if err := rows.Scan(&s.ID, &s.Goal, &s.Cron, &s.TimeZone, &nextMs, &s.Skipped, &s.Paused); err != nil {
					return "", err
				}
				s.NextRun = time.UnixMilli(nextMs).UTC().Format(time.RFC3339)
				list = append(list, s)
			}
			if err := rows.Err(); err != nil {
				return "", err
			}
			out, err := json.Marshal(list)
			return string(out), err
		},
	}
}

func ScheduleCancel(db *store.DB) Tool {
	return Tool{
		Name:        "schedule_cancel",
		Description: "Stops a schedule by id. Runs already started are not affected.",
		Schema:      json.RawMessage(`{"type":"object","properties":{"id":{"type":"integer"}},"required":["id"]}`),
		Effect:      SideEffecting,
		Run: func(ctx context.Context, args json.RawMessage) (string, error) {
			var in struct{ ID int64 }
			if err := json.Unmarshal(args, &in); err != nil {
				return refused("the arguments do not match the schema")
			}
			res, err := db.Write.ExecContext(ctx, `UPDATE schedules SET enabled = 0 WHERE id = ? AND enabled = 1`, in.ID)
			if err != nil {
				return "", err
			}
			if n, err := res.RowsAffected(); err != nil {
				return "", err
			} else if n == 0 {
				return refused("no active schedule %d", in.ID)
			}
			return fmt.Sprintf("schedule %d cancelled", in.ID), nil
		},
	}
}
