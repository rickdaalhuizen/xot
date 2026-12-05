package run_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/rickdaalhuizen/xot/internal/run"
	"github.com/rickdaalhuizen/xot/internal/testkit"
)

func TestCancelStopsARunningRunBeforeTheProviderReportsUsage(t *testing.T) {
	db, v := testkit.Open(t)
	saveKey(t, db, v, "openai", testServerHost)
	providerURL, _ := testkit.PausingProvider(t, testkit.Fixture(t, "openai_usage.sse"))
	testkit.Set(t, db, "openai_base_url", providerURL)
	engine := testkit.StartEngine(t, db, v)
	runID := submit(t, engine, "hi")
	waitFor(t, engine, runID, func(events []run.Event, _ run.State) bool { return len(events) == 2 })

	if err := engine.Cancel(context.Background(), runID); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	events, state := waitTerminal(t, engine, runID)

	if state != run.Cancelled {
		t.Fatalf("state = %q, want cancelled", state)
	}
	if last := events[len(events)-1]; last.Kind != "state" || last.Payload != `{"state":"cancelled"}` {
		t.Errorf("last event = %+v, want the cancelled state", last)
	}
	if status := value[string](t, db, `SELECT t.status FROM tasks t JOIN runs r ON r.task_id = t.id WHERE r.id = ?`, runID); status != "cancelled" {
		t.Errorf("task status = %q, want cancelled", status)
	}
	if n := value[int](t, db, `SELECT COUNT(*) FROM usage_calls WHERE run_id = ?`, runID); n != 0 {
		t.Errorf("a cancelled run wrote %d usage rows, want 0: the stream had reported no usage yet", n)
	}
	if n := value[int](t, db, `SELECT COUNT(*) FROM messages WHERE role = 'assistant'`); n != 0 {
		t.Errorf("a cancelled run stored %d assistant messages, want 0", n)
	}
}

func TestCancelStopsAQueuedRunBeforeItReachesTheProvider(t *testing.T) {
	ctx := context.Background()
	db, v := testkit.Open(t)
	saveKey(t, db, v, "openai", testServerHost)
	providerURL, release := testkit.PausingProvider(t, testkit.Fixture(t, "openai_basic.sse"))
	testkit.Set(t, db, "openai_base_url", providerURL)
	engine := testkit.StartEngine(t, db, v)
	first := submit(t, engine, "first")
	waitFor(t, engine, first, func(events []run.Event, _ run.State) bool { return len(events) == 2 })
	queued := submit(t, engine, "second")

	if err := engine.Cancel(ctx, queued); err != nil {
		t.Fatalf("Cancel: %v", err)
	}

	want := []run.Event{{Seq: 1, Kind: "state", Payload: `{"state":"cancelled"}`}}
	if events, state, err := engine.Events(ctx, queued, 0); err != nil || state != run.Cancelled || !slices.Equal(events, want) {
		t.Fatalf("after Cancel: events %+v, state %q, err %v, want %+v and cancelled", events, state, err, want)
	}
	if status := value[string](t, db, `SELECT t.status FROM tasks t JOIN runs r ON r.task_id = t.id WHERE r.id = ?`, queued); status != "cancelled" {
		t.Errorf("task status = %q, want cancelled", status)
	}

	release()
	if _, state := waitTerminal(t, engine, first); state != run.Succeeded {
		t.Errorf("the run ahead of it ended %q, want succeeded", state)
	}
	waitTerminal(t, engine, submit(t, engine, "third"))
	if events, state, err := engine.Events(ctx, queued, 0); err != nil || state != run.Cancelled || !slices.Equal(events, want) {
		t.Errorf("after the worker moved on: events %+v, state %q, err %v, want %+v and cancelled", events, state, err, want)
	}
}

func TestCancelRefusesARunThatAlreadyEnded(t *testing.T) {
	ctx := context.Background()
	db, v := testkit.Open(t)
	saveKey(t, db, v, "openai", testServerHost)
	providerURL, _ := testkit.Provider(t, http.StatusOK, testkit.Fixture(t, "openai_basic.sse"))
	testkit.Set(t, db, "openai_base_url", providerURL)
	engine := testkit.StartEngine(t, db, v)
	runID := submit(t, engine, "hi")
	waitTerminal(t, engine, runID)

	if err := engine.Cancel(ctx, runID); !errors.Is(err, run.ErrFinished) {
		t.Errorf("Cancel = %v, want ErrFinished", err)
	}
	if _, state, err := engine.Events(ctx, runID, 0); err != nil || state != run.Succeeded {
		t.Errorf("state = %q, err %v, want succeeded", state, err)
	}
}

func TestCancelReportsAnUnknownRun(t *testing.T) {
	db, v := testkit.Open(t)
	engine := testkit.StartEngine(t, db, v)

	if err := engine.Cancel(context.Background(), 1); !errors.Is(err, run.ErrNotFound) {
		t.Errorf("Cancel = %v, want ErrNotFound", err)
	}
}
