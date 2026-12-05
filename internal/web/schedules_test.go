package web_test

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestSchedulesListActiveOnesAndCancelStopsOne(t *testing.T) {
	a := start(t, unusedProviderURL)
	for _, goal := range []string{"check mail", "water plants"} {
		if _, err := a.db.Write.Exec(`INSERT INTO schedules (goal, cap_usd_micros, cron, time_zone, next_run_at_unix_ms,
			missed_run_policy, catch_up_window_ms, enabled) VALUES (?, 1000, '0 8 * * *', 'Europe/Brussels', 5, 'skip', 0, 1)`, goal); err != nil {
			t.Fatal(err)
		}
	}

	if status, body := request(t, a.client, "POST", a.url+"/api/schedules/1/cancel", ""); status != http.StatusNoContent {
		t.Fatalf("cancel = %d %s, want 204", status, body)
	}
	if status, _ := request(t, a.client, "POST", a.url+"/api/schedules/1/cancel", ""); status != http.StatusNotFound {
		t.Errorf("cancelling twice = %d, want 404", status)
	}
	if status, _ := request(t, a.client, "POST", a.url+"/api/schedules/x/cancel", ""); status != http.StatusBadRequest {
		t.Errorf("cancel with a non-numeric id = %d, want 400", status)
	}

	status, body := request(t, a.client, "GET", a.url+"/api/schedules", "")
	if status != http.StatusOK {
		t.Fatalf("GET /api/schedules = %d %s", status, body)
	}
	var list []struct {
		ID   int64
		Goal string
	}
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].ID != 2 || list[0].Goal != "water plants" {
		t.Errorf("active schedules = %+v, want only id 2 water plants", list)
	}
}

func TestNoSchedulesIsAnEmptyList(t *testing.T) {
	a := start(t, unusedProviderURL)
	if status, body := request(t, a.client, "GET", a.url+"/api/schedules", ""); status != http.StatusOK || body != "[]\n" {
		t.Errorf("GET /api/schedules = %d %q, want 200 []", status, body)
	}
}

func TestRunningAScheduleReturnsTheQueuedRun(t *testing.T) {
	a := start(t, unusedProviderURL)
	if _, err := a.db.Write.Exec(`INSERT INTO schedules (goal, cap_usd_micros, cron, time_zone, next_run_at_unix_ms,
		missed_run_policy, catch_up_window_ms, enabled) VALUES ('check mail', 1000, '0 8 * * *', 'Europe/Brussels', 5, 'skip', 0, 1)`); err != nil {
		t.Fatal(err)
	}

	status, body := request(t, a.client, "POST", a.url+"/api/schedules/1/run", "")
	if status != http.StatusOK {
		t.Fatalf("run = %d %s, want 200", status, body)
	}
	var got struct {
		RunID int64 `json:"run_id"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil || got.RunID != 1 {
		t.Errorf("body = %q, want run_id 1", body)
	}
	if status, _ := request(t, a.client, "POST", a.url+"/api/schedules/2/run", ""); status != http.StatusNotFound {
		t.Errorf("running an unknown schedule = %d, want 404", status)
	}
	if status, _ := request(t, a.client, "POST", a.url+"/api/schedules/x/run", ""); status != http.StatusBadRequest {
		t.Errorf("running a non-numeric id = %d, want 400", status)
	}
}

func TestResumingAPausedScheduleClearsItsPause(t *testing.T) {
	a := start(t, unusedProviderURL)
	if _, err := a.db.Write.Exec(`INSERT INTO schedules (goal, cap_usd_micros, cron, time_zone, next_run_at_unix_ms,
		missed_run_policy, catch_up_window_ms, enabled, paused_at_unix_ms) VALUES ('check mail', 1000, '0 8 * * *', 'Europe/Brussels', 5, 'skip', 0, 1, 7)`); err != nil {
		t.Fatal(err)
	}

	_, body := request(t, a.client, "GET", a.url+"/api/schedules", "")
	var list []struct {
		PausedAt *int64 `json:"paused_at_unix_ms"`
	}
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].PausedAt == nil || *list[0].PausedAt != 7 {
		t.Fatalf("list = %s, want one schedule paused at 7", body)
	}

	if status, body := request(t, a.client, "POST", a.url+"/api/schedules/1/resume", ""); status != http.StatusNoContent {
		t.Fatalf("resume = %d %s, want 204", status, body)
	}
	if status, _ := request(t, a.client, "POST", a.url+"/api/schedules/1/resume", ""); status != http.StatusNotFound {
		t.Errorf("resuming an active schedule = %d, want 404", status)
	}
	if status, _ := request(t, a.client, "POST", a.url+"/api/schedules/9/resume", ""); status != http.StatusNotFound {
		t.Errorf("resuming a missing schedule = %d, want 404", status)
	}
	if status, _ := request(t, a.client, "POST", a.url+"/api/schedules/x/resume", ""); status != http.StatusBadRequest {
		t.Errorf("resume with a non-numeric id = %d, want 400", status)
	}
}
