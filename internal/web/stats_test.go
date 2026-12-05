package web_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

type statsBody struct {
	MonthCost int64 `json:"month_cost_usd_micros"`
	Days      []struct {
		Day  string
		Cost int64 `json:"cost_usd_micros"`
	}
	Runs []struct {
		ID         int64
		State      string
		DurationMs float64 `json:"duration_ms"`
	}
	RunStateCounts map[string]int64 `json:"run_state_counts"`
	PeakRSSBytes   int64            `json:"peak_rss_bytes"`
	CPUSeconds     float64          `json:"cpu_seconds"`
}

func TestStatsSumsCostPerDayAndTimesFinishedRuns(t *testing.T) {
	a := start(t, unusedProviderURL)
	now := time.Now().UnixMilli()
	if _, err := a.db.Write.Exec(`INSERT INTO tasks (id, goal, status, cap_usd_micros, created_at_unix_ms) VALUES (1, 'g', 'done', 0, 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Write.Exec(`INSERT INTO runs (id, task_id, state, created_at_unix_ms) VALUES (1, 1, 'succeeded', ?)`, now-3000); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Write.Exec(`INSERT INTO run_events (run_id, seq, kind, payload_json, created_at_unix_ms) VALUES (1, 1, 'done', '{}', ?)`, now-1000); err != nil {
		t.Fatal(err)
	}
	for _, micros := range []int64{1500, 2500} {
		if _, err := a.db.Write.Exec(`INSERT INTO usage_calls (run_id, provider, model, input_tokens, cache_read_tokens, cache_write_tokens, output_tokens, reserved_usd_micros, cost_usd_micros, created_at_unix_ms)
			VALUES (1, 'openai', 'm', 10, 0, 0, 5, 0, ?, ?)`, micros, now); err != nil {
			t.Fatal(err)
		}
	}

	status, body := request(t, a.client, "GET", a.url+"/api/stats", "")
	if status != http.StatusOK {
		t.Fatalf("GET /api/stats = %d %s", status, body)
	}
	var got statsBody
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Days) != 14 || got.Days[13].Cost != 4000 || got.Days[0].Cost != 0 {
		t.Errorf("days = %+v, want 14 entries with 4000 micros today", got.Days)
	}
	if len(got.Runs) != 1 || got.Runs[0].DurationMs != 2000 {
		t.Errorf("runs = %+v, want one run of 2000 ms", got.Runs)
	}
	if got.RunStateCounts["succeeded"] != 1 {
		t.Errorf("state counts = %v, want one succeeded", got.RunStateCounts)
	}
}

func TestStatsIsOpenOnlyWithTheCookie(t *testing.T) {
	a := start(t, unusedProviderURL)
	if status, _ := request(t, anonymous(), "GET", a.url+"/api/stats", ""); status != http.StatusUnauthorized {
		t.Errorf("GET /api/stats without a cookie = %d, want 401", status)
	}
}

func TestStatsReportsPeakMemoryInBytes(t *testing.T) {
	a := start(t, unusedProviderURL)

	status, body := request(t, a.client, "GET", a.url+"/api/stats", "")
	if status != http.StatusOK {
		t.Fatalf("GET /api/stats = %d %s", status, body)
	}
	var got statsBody
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	if got.PeakRSSBytes < 2<<20 || got.PeakRSSBytes > 16<<30 {
		t.Errorf("peak_rss_bytes = %d, want between 2 MiB and 16 GiB for a running Go process", got.PeakRSSBytes)
	}
	if got.CPUSeconds <= 0 {
		t.Errorf("cpu_seconds = %v, want above 0", got.CPUSeconds)
	}
}
