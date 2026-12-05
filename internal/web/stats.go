package web

import (
	"net/http"
	"runtime"
	"syscall"
	"time"

	"github.com/rickdaalhuizen/xot/internal/store"
)

const (
	statsDays = 14
	statsRuns = 20
)

var startedAt = time.Now()

type statsDay struct {
	Day       string `json:"day"`
	CostMicro int64  `json:"cost_usd_micros"`
}

type statsRun struct {
	ID         int64   `json:"id"`
	State      string  `json:"state"`
	DurationMs float64 `json:"duration_ms"`
}

type statsReport struct {
	UptimeSeconds  int64            `json:"uptime_seconds"`
	PeakRSSBytes   int64            `json:"peak_rss_bytes"`
	CPUSeconds     float64          `json:"cpu_seconds"`
	DBBytes        int64            `json:"db_bytes"`
	MonthCostMicro int64            `json:"month_cost_usd_micros"`
	MonthTokens    int64            `json:"month_tokens"`
	Days           []statsDay       `json:"days"`
	Runs           []statsRun       `json:"runs"`
	RunStateCounts map[string]int64 `json:"run_state_counts"`
}

func stats(db *store.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		now := time.Now().UTC()
		report := statsReport{
			UptimeSeconds:  int64(time.Since(startedAt).Seconds()),
			Days:           make([]statsDay, statsDays),
			Runs:           []statsRun{},
			RunStateCounts: map[string]int64{},
		}
		var usage syscall.Rusage
		if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
			fail(w, err)
			return
		}
		report.PeakRSSBytes = int64(usage.Maxrss)
		if runtime.GOOS != "darwin" {
			report.PeakRSSBytes *= 1024
		}
		report.CPUSeconds = float64(usage.Utime.Nano()+usage.Stime.Nano()) / 1e9

		monthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).UnixMilli()
		if err := db.Read.QueryRowContext(r.Context(), `SELECT
				(SELECT page_count * page_size FROM pragma_page_count, pragma_page_size),
				COALESCE(SUM(cost_usd_micros), 0),
				COALESCE(SUM(input_tokens + output_tokens), 0)
			FROM usage_calls WHERE created_at_unix_ms >= ?`, monthStart).
			Scan(&report.DBBytes, &report.MonthCostMicro, &report.MonthTokens); err != nil {
			fail(w, err)
			return
		}

		index := map[string]int{}
		for i := range report.Days {
			day := now.AddDate(0, 0, i-statsDays+1).Format("2006-01-02")
			report.Days[i].Day = day
			index[day] = i
		}
		rows, err := db.Read.QueryContext(r.Context(), `SELECT
				strftime('%Y-%m-%d', created_at_unix_ms / 1000, 'unixepoch'), SUM(cost_usd_micros)
			FROM usage_calls WHERE created_at_unix_ms >= ? GROUP BY 1`,
			now.AddDate(0, 0, -statsDays+1).Truncate(24*time.Hour).UnixMilli())
		if err != nil {
			fail(w, err)
			return
		}
		defer rows.Close()
		for rows.Next() {
			var day string
			var cost int64
			if err := rows.Scan(&day, &cost); err != nil {
				fail(w, err)
				return
			}
			if i, ok := index[day]; ok {
				report.Days[i].CostMicro = cost
			}
		}
		if err := rows.Err(); err != nil {
			fail(w, err)
			return
		}

		states, err := db.Read.QueryContext(r.Context(), `SELECT state, COUNT(*) FROM runs GROUP BY state`)
		if err != nil {
			fail(w, err)
			return
		}
		defer states.Close()
		for states.Next() {
			var state string
			var n int64
			if err := states.Scan(&state, &n); err != nil {
				fail(w, err)
				return
			}
			report.RunStateCounts[state] = n
		}
		if err := states.Err(); err != nil {
			fail(w, err)
			return
		}

		recent, err := db.Read.QueryContext(r.Context(), `SELECT id, state, duration_ms FROM (
				SELECT r.id, r.state,
					COALESCE((SELECT MAX(e.created_at_unix_ms) FROM run_events e WHERE e.run_id = r.id), r.created_at_unix_ms)
						- r.created_at_unix_ms AS duration_ms
				FROM runs r WHERE r.state NOT IN ('queued', 'running', 'awaiting_approval')
				ORDER BY r.id DESC LIMIT ?) ORDER BY id`, statsRuns)
		if err != nil {
			fail(w, err)
			return
		}
		defer recent.Close()
		for recent.Next() {
			var run statsRun
			if err := recent.Scan(&run.ID, &run.State, &run.DurationMs); err != nil {
				fail(w, err)
				return
			}
			report.Runs = append(report.Runs, run)
		}
		if err := recent.Err(); err != nil {
			fail(w, err)
			return
		}
		writeJSON(w, report)
	}
}
