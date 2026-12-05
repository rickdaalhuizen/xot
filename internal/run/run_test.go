package run_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/quick"
	"time"

	"github.com/rickdaalhuizen/xot/internal/run"
	"github.com/rickdaalhuizen/xot/internal/store"
	"github.com/rickdaalhuizen/xot/internal/testkit"
	"github.com/rickdaalhuizen/xot/internal/vault"
)

const testServerHost = "127.0.0.1"

func saveKey(t *testing.T, db *store.DB, v *vault.Vault, name, allowedHost string) {
	t.Helper()
	nonce, ciphertext := v.Seal([]byte("sk-test-key"))
	if _, err := db.Write.Exec(`INSERT INTO credentials (name, allowed_host, ciphertext, nonce, created_at_unix_ms)
		VALUES (?, ?, ?, ?, 0)`, name, allowedHost, ciphertext, nonce); err != nil {
		t.Fatal(err)
	}
}

func usageRow(t *testing.T, db *store.DB, runID int64) (providerName, model string, counts []int64) {
	t.Helper()
	counts = make([]int64, 5)
	var reserved int64
	if err := db.Read.QueryRow(`SELECT provider, model, input_tokens, cache_read_tokens, cache_write_tokens,
		output_tokens, reserved_usd_micros, cost_usd_micros FROM usage_calls WHERE run_id = ?`, runID).
		Scan(&providerName, &model, &counts[0], &counts[1], &counts[2], &counts[3], &reserved, &counts[4]); err != nil {
		t.Fatalf("usage_calls: %v", err)
	}
	if reserved < counts[4] {
		t.Errorf("reserved %d micro-USD is below the settled cost %d", reserved, counts[4])
	}
	return providerName, model, counts
}

func submit(t *testing.T, engine *run.Engine, body string) int64 {
	t.Helper()
	runID, err := engine.Submit(context.Background(), body)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	return runID
}

func value[T any](t *testing.T, db *store.DB, query string, args ...any) T {
	t.Helper()
	var v T
	if err := db.Read.QueryRow(query, args...).Scan(&v); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return v
}

func waitFor(t *testing.T, engine *run.Engine, runID int64, done func([]run.Event, run.State) bool) ([]run.Event, run.State) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		changed := engine.Changed()
		events, state, err := engine.Events(context.Background(), runID, 0)
		if err != nil {
			t.Fatalf("Events: %v", err)
		}
		if done(events, state) {
			return events, state
		}
		select {
		case <-changed:
		case <-deadline:
			t.Fatalf("run %d: timed out in state %s with %d events", runID, state, len(events))
		}
	}
}

func waitTerminal(t *testing.T, engine *run.Engine, runID int64) ([]run.Event, run.State) {
	t.Helper()
	return waitFor(t, engine, runID, func(_ []run.Event, state run.State) bool { return state.Terminal() })
}

func failureReason(t *testing.T, events []run.Event) string {
	t.Helper()
	last := events[len(events)-1]
	var payload struct {
		State string `json:"state"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(last.Payload), &payload); err != nil {
		t.Fatalf("payload %s: %v", last.Payload, err)
	}
	if last.Kind != "state" || payload.State != "failed" || payload.Error == "" {
		t.Fatalf("last event = %+v, want a failed state event with an error text", last)
	}
	return payload.Error
}

func TestSubmitQueuesATaskAMessageAndARun(t *testing.T) {
	db, v := testkit.Open(t)
	engine := run.New(db, v)

	runID := submit(t, engine, "Hello")

	var taskID int64
	var goal, taskStatus string
	var scheduleID sql.NullInt64
	var fence int64
	if err := db.Read.QueryRow(`SELECT t.id, t.goal, t.status, t.schedule_id, r.fence_token
		FROM runs r JOIN tasks t ON t.id = r.task_id WHERE r.id = ?`, runID).
		Scan(&taskID, &goal, &taskStatus, &scheduleID, &fence); err != nil {
		t.Fatal(err)
	}
	if goal != "Hello" || taskStatus != "open" || scheduleID.Valid || fence != 0 {
		t.Errorf("task goal = %q, status = %q, schedule = %v, run fence = %d, want Hello, open, NULL, 0",
			goal, taskStatus, scheduleID, fence)
	}

	var role, body string
	if err := db.Read.QueryRow(`SELECT role, body FROM messages WHERE task_id = ?`, taskID).Scan(&role, &body); err != nil {
		t.Fatal(err)
	}
	if role != "user" || body != "Hello" {
		t.Errorf("message = %s %q, want user Hello", role, body)
	}

	events, state, err := engine.Events(context.Background(), runID, 0)
	if err != nil || state != run.Queued || len(events) != 0 {
		t.Errorf("Events = %v, %s, %v, want no events in state queued", events, state, err)
	}
}

func TestEventsReportsAnUnknownRun(t *testing.T) {
	db, v := testkit.Open(t)
	engine := run.New(db, v)

	if _, _, err := engine.Events(context.Background(), 999, 0); err != run.ErrNotFound {
		t.Errorf("Events on an unknown run: err = %v, want ErrNotFound", err)
	}
}

func replayedText(t *testing.T, events []run.Event) string {
	t.Helper()
	var text strings.Builder
	for _, event := range events {
		if event.Kind != "text_delta" {
			continue
		}
		var delta struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal([]byte(event.Payload), &delta); err != nil {
			t.Fatal(err)
		}
		text.WriteString(delta.Text)
	}
	return text.String()
}

func TestRunStreamsTheReplyAndRecordsIt(t *testing.T) {
	providerURL, requests := testkit.Provider(t, http.StatusOK, testkit.Fixture(t, "openai_usage.sse"))
	db, v := testkit.Open(t)
	saveKey(t, db, v, "openai", testServerHost)
	testkit.Set(t, db, "openai_base_url", providerURL)
	engine := testkit.StartEngine(t, db, v)

	runID := submit(t, engine, "Hello")
	events, state := waitTerminal(t, engine, runID)

	if state != run.Succeeded || len(events) < 2 || events[0].Payload != `{"state":"running"}` ||
		events[len(events)-1].Payload != `{"state":"succeeded"}` {
		t.Errorf("run ended %s with events %+v, want succeeded between running and succeeded states", state, events)
	}
	if got := replayedText(t, events); got != basicReply {
		t.Errorf("replayed text = %q, want %q", got, basicReply)
	}
	if got := requests(); len(got) != 1 || got[0].Get("Authorization") != "Bearer sk-test-key" {
		t.Errorf("provider saw %d requests, want one with the saved key as a bearer token", len(got))
	}

	if got := value[string](t, db, `SELECT m.body FROM messages m JOIN runs r ON r.task_id = m.task_id
		WHERE r.id = ? AND m.role = 'assistant'`, runID); got != basicReply {
		t.Errorf("assistant message = %q, want %q", got, basicReply)
	}
	if got := value[string](t, db, `SELECT t.status FROM tasks t JOIN runs r ON r.task_id = t.id WHERE r.id = ?`, runID); got != "done" {
		t.Errorf("task status = %s, want done", got)
	}
	if got := value[int64](t, db, `SELECT fence_token FROM runs WHERE id = ?`, runID); got != 1 {
		t.Errorf("fence_token = %d, want 1 after one lease", got)
	}

	provider, model, counts := usageRow(t, db, runID)
	if provider != "openai" || model != testkit.Model {
		t.Errorf("usage is booked on %s %s, want openai %s", provider, model, testkit.Model)
	}
	if want := []int64{22, 0, 0, 16, 28}; !slices.Equal(counts, want) {
		t.Errorf("usage = %v, want %v", counts, want)
	}
}

func TestRunUsesTheOpenAICompatibleEndpoint(t *testing.T) {
	providerURL, requests := testkit.Provider(t, http.StatusOK, testkit.Fixture(t, "openai_usage.sse"))
	db, v := testkit.Open(t)
	saveKey(t, db, v, "openai", testServerHost)
	testkit.Set(t, db, "openai_base_url", providerURL+"/compatible-mode/v1")
	testkit.Set(t, db, "openai_model", "qwen-plus")
	engine := testkit.StartEngine(t, db, v)

	runID := submit(t, engine, "你是谁？")
	events, state := waitTerminal(t, engine, runID)

	if state != run.Succeeded {
		t.Fatalf("run ended %s: %s", state, failureReason(t, events))
	}
	if got, want := value[string](t, db, `SELECT m.body FROM messages m JOIN runs r ON r.task_id = m.task_id
		WHERE r.id = ? AND m.role = 'assistant'`, runID), "我是来自阿里云的大规模语言模型，我叫千问。"; got != want {
		t.Errorf("assistant message = %q, want %q", got, want)
	}
	got := requests()
	if len(got) != 1 || got[0].Get("Authorization") != "Bearer sk-test-key" || got[0].Get("x-api-key") != "" {
		t.Errorf("provider saw %d requests, want one with the saved key as a bearer token and no x-api-key", len(got))
	}
	provider, model, counts := usageRow(t, db, runID)
	if provider != "openai" || model != "qwen-plus" {
		t.Errorf("usage is booked on %s %s, want openai qwen-plus", provider, model)
	}
	if want := []int64{22, 0, 0, 16, 28}; !slices.Equal(counts, want) {
		t.Errorf("usage = %v, want %v", counts, want)
	}
}

func TestProviderErrorFailsTheRun(t *testing.T) {
	providerURL, _ := testkit.Provider(t, http.StatusServiceUnavailable, []byte(`{"error":{"code":"Throttling","message":"Overloaded"}}`))
	db, v := testkit.Open(t)
	saveKey(t, db, v, "openai", testServerHost)
	testkit.Set(t, db, "openai_base_url", providerURL)
	engine := testkit.StartEngine(t, db, v)

	runID := submit(t, engine, "Hello")
	events, state := waitTerminal(t, engine, runID)

	if state != run.Failed {
		t.Fatalf("state = %s, want failed", state)
	}
	reason := failureReason(t, events)
	for _, want := range []string{"Throttling", "Overloaded"} {
		if !strings.Contains(reason, want) {
			t.Errorf("failure reason %q does not mention %q", reason, want)
		}
	}
	if n := value[int](t, db, `SELECT COUNT(*) FROM messages WHERE role = 'assistant'`); n != 0 {
		t.Errorf("%d assistant messages after a failed run, want 0", n)
	}
	if n := value[int](t, db, `SELECT COUNT(*) FROM usage_calls`); n != 0 {
		t.Errorf("%d usage rows after a failed run, want 0", n)
	}
	if got := value[string](t, db, `SELECT status FROM tasks`); got != "open" {
		t.Errorf("task status = %s, want open", got)
	}
}

func TestRunFailsWithoutCallingTheProviderWhenTheKeyIsUnusable(t *testing.T) {
	providerURL, requests := testkit.Provider(t, http.StatusOK, testkit.Fixture(t, "openai_basic.sse"))
	cases := []struct {
		name          string
		hostOfKey     map[string]string
		settings      map[string]string
		reasonMention string
	}{
		{name: "no key saved"},
		{
			name:      "key bound to another host",
			hostOfKey: map[string]string{"openai": "api.openai.com"},
		},
		{
			name:          "base URL without TLS on a remote host",
			hostOfKey:     map[string]string{"openai": "provider.invalid"},
			settings:      map[string]string{"openai_base_url": "http://provider.invalid/v1"},
			reasonMention: "https",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db, v := testkit.Open(t)
			for name, allowedHost := range c.hostOfKey {
				saveKey(t, db, v, name, allowedHost)
			}
			testkit.Set(t, db, "openai_base_url", providerURL)
			for key, value := range c.settings {
				testkit.Set(t, db, key, value)
			}
			before := len(requests())
			engine := testkit.StartEngine(t, db, v)

			events, state := waitTerminal(t, engine, submit(t, engine, "Hello"))

			if state != run.Failed {
				t.Fatalf("state = %s, want failed", state)
			}
			if reason := failureReason(t, events); !strings.Contains(reason, c.reasonMention) {
				t.Errorf("failure reason %q does not mention %q", reason, c.reasonMention)
			}
			if got := len(requests()) - before; got != 0 {
				t.Errorf("provider received %d requests, want 0", got)
			}
		})
	}
}

func TestAWorkerWithAStaleFenceWritesNothing(t *testing.T) {
	providerURL, release := testkit.PausingProvider(t, testkit.Fixture(t, "openai_basic.sse"))
	db, v := testkit.Open(t)
	saveKey(t, db, v, "openai", testServerHost)
	testkit.Set(t, db, "openai_base_url", providerURL)
	engine := testkit.StartEngine(t, db, v)

	stale := submit(t, engine, "first")
	waitFor(t, engine, stale, func(events []run.Event, _ run.State) bool { return len(events) == 2 })
	if _, err := db.Write.Exec(`UPDATE runs SET fence_token = fence_token + 1 WHERE id = ?`, stale); err != nil {
		t.Fatal(err)
	}
	release()
	// One run is active at a time, so the worker has left the stale run once this one ends.
	waitTerminal(t, engine, submit(t, engine, "second"))

	events, state, err := engine.Events(context.Background(), stale, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || state != run.Running {
		t.Errorf("stale run has %d events in state %s, want the 2 events from before the takeover and running", len(events), state)
	}
	if n := value[int](t, db, `SELECT COUNT(*) FROM messages m JOIN runs r ON r.task_id = m.task_id
		WHERE r.id = ? AND m.role = 'assistant'`, stale); n != 0 {
		t.Errorf("stale run wrote %d assistant messages, want 0", n)
	}
	if n := value[int](t, db, `SELECT COUNT(*) FROM usage_calls WHERE run_id = ?`, stale); n != 0 {
		t.Errorf("stale run wrote %d usage rows, want 0", n)
	}
}

func TestRecoverFailsARunLeftRunning(t *testing.T) {
	db, v := testkit.Open(t)
	engine := run.New(db, v)
	ctx := context.Background()

	leftRunning := submit(t, engine, "first")
	if _, err := db.Write.Exec(`UPDATE runs SET state = 'running', fence_token = 1 WHERE id = ?`, leftRunning); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Write.Exec(`INSERT INTO run_events (run_id, seq, kind, payload_json, created_at_unix_ms) VALUES
		(?1, 1, 'state', '{"state":"running"}', 0), (?1, 2, 'text_delta', '{"text":"Hel"}', 0)`, leftRunning); err != nil {
		t.Fatal(err)
	}
	queued := submit(t, engine, "second")

	if err := engine.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	events, state, err := engine.Events(ctx, leftRunning, 2)
	if err != nil {
		t.Fatal(err)
	}
	if state != run.Failed || len(events) != 1 || events[0].Seq != 3 {
		t.Fatalf("run left running: state %s, new events %+v, want failed with one event at seq 3", state, events)
	}
	failureReason(t, events)

	events, state, err = engine.Events(ctx, queued, 0)
	if err != nil || state != run.Queued || len(events) != 0 {
		t.Errorf("queued run after Recover: %v, %s, %v, want untouched", events, state, err)
	}
}

func TestReplayedDeltasAddUpToTheStoredReply(t *testing.T) {
	var stream atomic.Pointer[[]byte]
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(*stream.Load())
	}))
	t.Cleanup(provider.Close)
	db, v := testkit.Open(t)
	saveKey(t, db, v, "openai", testServerHost)
	testkit.Set(t, db, "openai_base_url", provider.URL)
	engine := testkit.StartEngine(t, db, v)

	replays := func(deltas []string) bool {
		var body bytes.Buffer
		for _, text := range deltas {
			data, err := json.Marshal(map[string]any{
				"choices": []map[string]any{{"index": 0, "delta": map[string]string{"content": text}}},
			})
			if err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&body, "data: %s\n\n", data)
		}
		body.WriteString(`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n")
		body.WriteString(`data: {"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1}}` + "\n\n")
		body.WriteString("data: [DONE]\n\n")
		streamBody := body.Bytes()
		stream.Store(&streamBody)

		runID := submit(t, engine, "go")
		events, state := waitTerminal(t, engine, runID)
		if state != run.Succeeded || len(events) > len(deltas)+2 {
			return false
		}
		var replayed strings.Builder
		for i, event := range events {
			if event.Seq != int64(i+1) {
				return false
			}
			if event.Kind == "text_delta" {
				var payload struct {
					Text string `json:"text"`
				}
				if err := json.Unmarshal([]byte(event.Payload), &payload); err != nil {
					t.Fatal(err)
				}
				replayed.WriteString(payload.Text)
			}
		}
		stored := value[string](t, db, `SELECT m.body FROM messages m JOIN runs r ON r.task_id = m.task_id
			WHERE r.id = ? AND m.role = 'assistant'`, runID)
		return stored == strings.Join(deltas, "") && replayed.String() == stored
	}
	if err := quick.Check(replays, &quick.Config{MaxCount: 25}); err != nil {
		t.Error(err)
	}
}
