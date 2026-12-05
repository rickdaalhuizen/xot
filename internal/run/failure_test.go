package run_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/rickdaalhuizen/xot/internal/run"
	"github.com/rickdaalhuizen/xot/internal/testkit"
)

func TestAReplyCutOffAtTheTokenLimitFailsTheRunAndKeepsItsText(t *testing.T) {
	db, v := testkit.Open(t)
	saveKey(t, db, v, "openai", testServerHost)
	stream := testkit.Swap(t, testkit.Fixture(t, "openai_usage.sse"), `"finish_reason":"stop"`, `"finish_reason":"length"`)
	providerURL, _ := testkit.Provider(t, http.StatusOK, stream)
	testkit.Set(t, db, "openai_base_url", providerURL)
	engine := testkit.StartEngine(t, db, v)

	runID := submit(t, engine, "hi")
	events, state := waitTerminal(t, engine, runID)

	if state != run.Failed {
		t.Fatalf("state = %q, want failed", state)
	}
	if reason := failureReason(t, events); !strings.Contains(reason, "max_tokens") {
		t.Errorf("failure reason %q does not name max_tokens", reason)
	}
	if shown := replayedText(t, events); shown != basicReply {
		t.Errorf("the event log shows %q, want the partial reply %q", shown, basicReply)
	}
	if _, _, counts := usageRow(t, db, runID); !slices.Equal(counts, []int64{22, 0, 0, 16, 28}) {
		t.Errorf("usage = %v, want the tokens the provider reported", counts)
	}
	if n := value[int](t, db, `SELECT COUNT(*) FROM messages WHERE role = 'assistant'`); n != 0 {
		t.Errorf("a failed run stored %d assistant messages, want 0", n)
	}
}

func TestAStreamThatEndsEarlyFailsTheRunAndRecordsTheTokensItReported(t *testing.T) {
	db, v := testkit.Open(t)
	saveKey(t, db, v, "openai", testServerHost)
	stream := testkit.Before(t, testkit.Fixture(t, "openai_usage.sse"), "data: [DONE]")
	providerURL, _ := testkit.Provider(t, http.StatusOK, stream)
	testkit.Set(t, db, "openai_base_url", providerURL)
	engine := testkit.StartEngine(t, db, v)

	runID := submit(t, engine, "hi")
	events, state := waitTerminal(t, engine, runID)

	if state != run.Failed {
		t.Fatalf("state = %q, want failed", state)
	}
	failureReason(t, events)
	if _, _, counts := usageRow(t, db, runID); !slices.Equal(counts, []int64{22, 0, 0, 16, 28}) {
		t.Errorf("usage = %v, want the tokens of the usage chunk", counts)
	}
}
