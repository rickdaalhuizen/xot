package run_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rickdaalhuizen/xot/internal/run"
	"github.com/rickdaalhuizen/xot/internal/store"
	"github.com/rickdaalhuizen/xot/internal/testkit"
	"github.com/rickdaalhuizen/xot/internal/tool"
)

func approvalFixture(t *testing.T, sideEffect bool) (*run.Engine, *store.DB, *[]string, func() [][]byte) {
	t.Helper()
	providerURL, requestBodies := testkit.ScriptedProvider(t,
		testkit.Fixture(t, "openai_tool_call.sse"), testkit.Fixture(t, "openai_basic.sse"))
	db, v := testkit.Open(t)
	saveKey(t, db, v, "openai", testServerHost)
	calls := &[]string{}
	testkit.Set(t, db, "openai_base_url", providerURL)
	engine := testkit.StartEngine(t, db, v, weatherTool(sideEffect, calls))
	return engine, db, calls, requestBodies
}

func awaitApproval(t *testing.T, engine *run.Engine, runID int64) run.Approval {
	t.Helper()
	waitFor(t, engine, runID, func(_ []run.Event, state run.State) bool { return state == run.AwaitingApproval })
	pending, err := engine.Pending(context.Background())
	if err != nil || len(pending) != 1 || pending[0].RunID != runID {
		t.Fatalf("Pending = %+v, %v, want exactly the approval of run %d", pending, err, runID)
	}
	return pending[0]
}

func TestASideEffectingToolWaitsForAnApprovalThatStoresItsExactArguments(t *testing.T) {
	engine, db, calls, requestBodies := approvalFixture(t, true)
	runID := submit(t, engine, "weather")

	approval := awaitApproval(t, engine, runID)

	if len(*calls) != 0 {
		t.Fatalf("the tool ran %d times before any approval", len(*calls))
	}
	var stored struct{ Location string }
	if err := json.Unmarshal(approval.Args, &stored); err != nil || stored.Location != "San Francisco, CA" {
		t.Errorf("approval args = %s, want the model's location San Francisco, CA", approval.Args)
	}
	sum := sha256.Sum256(approval.Args)
	if got := value[string](t, db, `SELECT args_sha256 FROM approvals WHERE id = ?`, approval.ID); got != hex.EncodeToString(sum[:]) {
		t.Errorf("args_sha256 = %s, want %s", got, hex.EncodeToString(sum[:]))
	}
	if remaining := time.Until(time.UnixMilli(approval.ExpiresAtUnixMs)); remaining <= 0 || remaining > 15*time.Minute {
		t.Errorf("approval expires in %s, want within 15 minutes", remaining)
	}

	if err := engine.Decide(context.Background(), approval.ID, true); err != nil {
		t.Fatalf("Decide: %v", err)
	}
	events, state := waitTerminal(t, engine, runID)

	if state != run.Succeeded {
		t.Fatalf("run ended %s, want succeeded: %+v", state, events)
	}
	if len(*calls) != 1 || (*calls)[0] != string(approval.Args) {
		t.Errorf("tool calls = %v, want one call with exactly the stored args %s", *calls, approval.Args)
	}
	if got := value[string](t, db, `SELECT status FROM approvals WHERE id = ?`, approval.ID); got != "executed" {
		t.Errorf("approval status = %s, want executed", got)
	}
	if result := decodeWire(t, requestBodies()[1]).Messages[3]; result.Role != "tool" || result.Content != "15 C" {
		t.Errorf("result = %+v, want the tool message with 15 C", result)
	}
	if err := engine.Decide(context.Background(), approval.ID, true); !errors.Is(err, run.ErrNotPending) {
		t.Errorf("a second Decide = %v, want ErrNotPending: an approval runs once", err)
	}
}

func TestADeniedCallGivesTheModelAnErrorResultAndNeverRuns(t *testing.T) {
	engine, _, calls, requestBodies := approvalFixture(t, true)
	runID := submit(t, engine, "weather")
	approval := awaitApproval(t, engine, runID)

	if err := engine.Decide(context.Background(), approval.ID, false); err != nil {
		t.Fatalf("Decide: %v", err)
	}
	_, state := waitTerminal(t, engine, runID)

	if state != run.Succeeded || len(*calls) != 0 {
		t.Fatalf("state %s with %d tool calls, want succeeded with 0", state, len(*calls))
	}
	if result := decodeWire(t, requestBodies()[1]).Messages[3]; result.Role != "tool" || result.Content == "15 C" {
		t.Errorf("result = %+v, want the tool message with the refusal, not the tool output", result)
	}
}

func TestChangedArgumentsAreNotRunUnderAnApproval(t *testing.T) {
	engine, db, calls, _ := approvalFixture(t, true)
	runID := submit(t, engine, "weather")
	approval := awaitApproval(t, engine, runID)
	if _, err := db.Write.Exec(`UPDATE approvals SET args_json = '{"location":"Rome"}' WHERE id = ?`, approval.ID); err != nil {
		t.Fatal(err)
	}

	if err := engine.Decide(context.Background(), approval.ID, true); err != nil {
		t.Fatalf("Decide: %v", err)
	}
	events, state := waitTerminal(t, engine, runID)

	if state != run.Failed || len(*calls) != 0 {
		t.Fatalf("state %s with %d tool calls, want failed with 0", state, len(*calls))
	}
	if reason := failureReason(t, events); !strings.Contains(reason, "hash") {
		t.Errorf("failure reason = %q, want it to name the hash mismatch", reason)
	}
}

func TestAnExpiredApprovalEndsTheRunExpiredAndNeverRuns(t *testing.T) {
	engine, db, calls, _ := approvalFixture(t, true)
	runID := submit(t, engine, "weather")
	approval := awaitApproval(t, engine, runID)
	if _, err := db.Write.Exec(`UPDATE approvals SET expires_at_unix_ms = ? WHERE id = ?`,
		time.Now().Add(150*time.Millisecond).UnixMilli(), approval.ID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)

	if err := engine.Decide(context.Background(), approval.ID, true); !errors.Is(err, run.ErrNotPending) {
		t.Fatalf("Decide after the expiry = %v, want ErrNotPending", err)
	}
	_, state := waitTerminal(t, engine, runID)

	if state != run.Expired || len(*calls) != 0 {
		t.Fatalf("state %s with %d tool calls, want expired with 0", state, len(*calls))
	}
	if got := value[string](t, db, `SELECT status FROM approvals WHERE id = ?`, approval.ID); got != "expired" {
		t.Errorf("approval status = %s, want expired", got)
	}
	if got := value[string](t, db, `SELECT status FROM tasks`); got != "open" {
		t.Errorf("task status = %s, want open: nothing was done", got)
	}
}

func TestAFailingSideEffectingCallRunsOnceAndInterruptsTheRun(t *testing.T) {
	providerURL, requestBodies := testkit.ScriptedProvider(t,
		testkit.Fixture(t, "openai_tool_call.sse"), testkit.Fixture(t, "openai_basic.sse"))
	db, v := testkit.Open(t)
	saveKey(t, db, v, "openai", testServerHost)
	var calls atomic.Int32
	failing := weatherTool(true, &[]string{})
	failing.Run = func(context.Context, json.RawMessage) (string, error) {
		calls.Add(1)
		return "", errors.New("connection reset")
	}
	testkit.Set(t, db, "openai_base_url", providerURL)
	engine := testkit.StartEngine(t, db, v, failing)
	runID := submit(t, engine, "weather")
	approval := awaitApproval(t, engine, runID)

	if err := engine.Decide(context.Background(), approval.ID, true); err != nil {
		t.Fatalf("Decide: %v", err)
	}
	_, state := waitTerminal(t, engine, runID)

	if calls.Load() != 1 {
		t.Errorf("a failing side-effecting tool ran %d times, want 1", calls.Load())
	}
	if state != run.Interrupted {
		t.Errorf("run ended %s, want interrupted: the outcome of the call is unknown", state)
	}
	if got := len(requestBodies()); got != 1 {
		t.Errorf("provider saw %d requests, want 1: the model is not asked to try again", got)
	}
}

func TestDecideRefusesAnUnknownApproval(t *testing.T) {
	engine, _, _, _ := approvalFixture(t, true)
	if err := engine.Decide(context.Background(), 9999, true); !errors.Is(err, run.ErrNotFound) {
		t.Errorf("Decide = %v, want ErrNotFound", err)
	}
}

func TestCancellingARunThatAwaitsApprovalExpiresTheApproval(t *testing.T) {
	engine, db, calls, _ := approvalFixture(t, true)
	runID := submit(t, engine, "weather")
	approval := awaitApproval(t, engine, runID)

	if err := engine.Cancel(context.Background(), runID); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	_, state := waitTerminal(t, engine, runID)

	if state != run.Cancelled || len(*calls) != 0 {
		t.Fatalf("state %s with %d tool calls, want cancelled with 0", state, len(*calls))
	}
	if got := value[string](t, db, `SELECT status FROM approvals WHERE id = ?`, approval.ID); got != "expired" {
		t.Errorf("approval status = %s, want expired", got)
	}
}

func readOnlyTool(failures int32, calls *atomic.Int32) tool.Tool {
	return tool.Tool{
		Name:        "get_weather",
		Description: "Get the current weather in a given location",
		Schema:      json.RawMessage(weatherSchema),
		Effect:      tool.ReadOnly,
		Run: func(context.Context, json.RawMessage) (string, error) {
			if calls.Add(1) <= failures {
				return "", errors.New("upstream down")
			}
			return "15 C", nil
		},
	}
}

func TestAReadOnlyCallRetriesOnceAndNoMore(t *testing.T) {
	for _, tc := range []struct {
		failures  int32
		wantCalls int32
		wantError bool
	}{{1, 2, false}, {5, 2, true}} {
		providerURL, requestBodies := testkit.ScriptedProvider(t,
			testkit.Fixture(t, "openai_tool_call.sse"), testkit.Fixture(t, "openai_basic.sse"))
		db, v := testkit.Open(t)
		saveKey(t, db, v, "openai", testServerHost)
		var calls atomic.Int32
		testkit.Set(t, db, "openai_base_url", providerURL)
		engine := testkit.StartEngine(t, db, v, readOnlyTool(tc.failures, &calls))

		waitTerminal(t, engine, submit(t, engine, "weather"))

		if calls.Load() != tc.wantCalls {
			t.Errorf("with %d failures the tool ran %d times, want %d", tc.failures, calls.Load(), tc.wantCalls)
		}
		if result := decodeWire(t, requestBodies()[1]).Messages[3]; (result.Content == "15 C") == tc.wantError {
			t.Errorf("with %d failures the tool message is %+v, want an error: %v", tc.failures, result, tc.wantError)
		}
	}
}

func TestRecoverMarksOnlyAnUnsettledExecutedCallInterrupted(t *testing.T) {
	db, v := testkit.Open(t)
	engine := run.New(db, v)
	ctx := context.Background()

	seed := func(body, state string, approvals, events string) int64 {
		id := submit(t, engine, body)
		if _, err := db.Write.Exec(`UPDATE runs SET state = ?, fence_token = 1 WHERE id = ?`, state, id); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Write.Exec(strings.ReplaceAll(approvals, "?RUN", strconv.FormatInt(id, 10))); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Write.Exec(strings.ReplaceAll(events, "?RUN", strconv.FormatInt(id, 10))); err != nil {
			t.Fatal(err)
		}
		return id
	}
	approval := func(status string) string {
		return `INSERT INTO approvals (id, run_id, tool_name, args_json, args_sha256, status, expires_at_unix_ms, created_at_unix_ms)
			VALUES (` + map[string]string{"executed": "101", "pending": "102", "settled": "103"}[status] +
			`, ?RUN, 't', '{}', '0000000000000000000000000000000000000000000000000000000000000000', '` + map[string]string{"executed": "executed", "pending": "pending", "settled": "executed"}[status] + `', 4102444800000, 0)`
	}
	approvalEvent := func(id string) string {
		return `(?RUN, 2, 'approval', '{"id":` + id + `}', 0)`
	}
	const head = `INSERT INTO run_events (run_id, seq, kind, payload_json, created_at_unix_ms) VALUES (?RUN, 1, 'state', '{"state":"running"}', 0)`

	unsettled := seed("a", "running", approval("executed"), head+`,`+approvalEvent("101"))
	settled := seed("b", "running", approval("settled"), head+`,`+approvalEvent("103")+`, (?RUN, 3, 'tool_result', '{}', 0)`)
	waiting := seed("c", "awaiting_approval", approval("pending"), head+`,`+approvalEvent("102"))
	queued := submit(t, engine, "d")

	if err := engine.Recover(ctx); err != nil {
		t.Fatalf("Recover: %v", err)
	}

	for id, want := range map[int64]run.State{unsettled: run.Interrupted, settled: run.Failed, waiting: run.Failed, queued: run.Queued} {
		if _, state, err := engine.Events(ctx, id, 0); err != nil || state != want {
			t.Errorf("run %d is %s (%v), want %s", id, state, err, want)
		}
	}
	if got := value[string](t, db, `SELECT status FROM approvals WHERE id = 102`); got != "expired" {
		t.Errorf("the pending approval of a recovered run is %s, want expired", got)
	}
	if got := value[string](t, db, `SELECT status FROM approvals WHERE id = 101`); got != "executed" {
		t.Errorf("an executed approval is %s after Recover, want executed (it ran)", got)
	}
}
