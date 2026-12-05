package web

import (
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/rickdaalhuizen/xot/internal/run"
	"github.com/rickdaalhuizen/xot/internal/store"
)

type schedule struct {
	ID            int64  `json:"id"`
	Goal          string `json:"goal"`
	Cron          string `json:"cron"`
	TimeZone      string `json:"time_zone"`
	NextRunUnixMs int64  `json:"next_run_at_unix_ms"`
	SkippedCount  int64  `json:"skipped_count"`
	PausedUnixMs  *int64 `json:"paused_at_unix_ms"`
}

func listSchedules(db *store.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rows, err := db.Read.QueryContext(r.Context(), `SELECT id, goal, cron, time_zone, next_run_at_unix_ms, skipped_count, paused_at_unix_ms
			FROM schedules WHERE enabled = 1 ORDER BY id`)
		if err != nil {
			fail(w, err)
			return
		}
		defer rows.Close()
		list := []schedule{}
		for rows.Next() {
			var s schedule
			if err := rows.Scan(&s.ID, &s.Goal, &s.Cron, &s.TimeZone, &s.NextRunUnixMs, &s.SkippedCount, &s.PausedUnixMs); err != nil {
				fail(w, err)
				return
			}
			list = append(list, s)
		}
		if err := rows.Err(); err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, list)
	}
}

func runSchedule(engine *run.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			http.Error(w, "schedule id is not a number", http.StatusBadRequest)
			return
		}
		runID, err := engine.RunSchedule(r.Context(), id)
		if errors.Is(err, sql.ErrNoRows) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, map[string]int64{"run_id": runID})
	}
}

func resumeSchedule(engine *run.Engine) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			http.Error(w, "schedule id is not a number", http.StatusBadRequest)
			return
		}
		err = engine.ResumeSchedule(r.Context(), id, time.Now())
		if errors.Is(err, sql.ErrNoRows) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			fail(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func cancelSchedule(db *store.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			http.Error(w, "schedule id is not a number", http.StatusBadRequest)
			return
		}
		res, err := db.Write.ExecContext(r.Context(), `UPDATE schedules SET enabled = 0 WHERE id = ? AND enabled = 1`, id)
		if err != nil {
			fail(w, err)
			return
		}
		n, err := res.RowsAffected()
		if err != nil {
			fail(w, err)
			return
		}
		if n == 0 {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
