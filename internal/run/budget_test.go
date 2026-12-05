package run_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/rickdaalhuizen/xot/internal/run"
	"github.com/rickdaalhuizen/xot/internal/testkit"
)

func TestARunStopsBeforeTheCallThatCouldPassACap(t *testing.T) {
	cases := []struct{ name, setting, value string }{
		{"task cap", "task_cap_usd", "0.0001"},
		{"monthly limit", "monthly_limit_usd", "0.001"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db, v := testkit.Open(t)
			saveKey(t, db, v, "openai", testServerHost)
			testkit.Set(t, db, c.setting, c.value)
			providerURL, headers := testkit.Provider(t, http.StatusOK, testkit.Fixture(t, "openai_basic.sse"))
			testkit.Set(t, db, "openai_base_url", providerURL)
			engine := testkit.StartEngine(t, db, v)

			runID := submit(t, engine, "hi")
			events, state := waitTerminal(t, engine, runID)

			if state != run.BudgetExceeded {
				t.Fatalf("state = %q, want budget_exceeded", state)
			}
			if n := len(headers()); n != 0 {
				t.Errorf("the provider got %d requests, want 0", n)
			}
			if status := value[string](t, db, `SELECT status FROM tasks`); status != "budget_exceeded" {
				t.Errorf("task status = %q, want budget_exceeded", status)
			}
			if last := events[len(events)-1]; !strings.Contains(last.Payload, "the next call can cost") {
				t.Errorf("last event %s gives no budget reason", last.Payload)
			}
		})
	}
}

func TestAModelWithoutAPriceFailsTheRunBeforeTheCall(t *testing.T) {
	db, v := testkit.Open(t)
	saveKey(t, db, v, "openai", testServerHost)
	testkit.Set(t, db, "openai_model", "fake-model")
	providerURL, headers := testkit.Provider(t, http.StatusOK, testkit.Fixture(t, "openai_basic.sse"))
	testkit.Set(t, db, "openai_base_url", providerURL)
	engine := testkit.StartEngine(t, db, v)

	runID := submit(t, engine, "hi")
	events, state := waitTerminal(t, engine, runID)

	if state != run.Failed {
		t.Fatalf("state = %q, want failed", state)
	}
	if reason := failureReason(t, events); !strings.Contains(reason, "fake-model") {
		t.Errorf("failure reason %q does not name the model", reason)
	}
	if n := len(headers()); n != 0 {
		t.Errorf("the provider got %d requests, want 0", n)
	}
}

// 22 input and 16 output tokens of qwen-plus at $0.40 and $1.20 per million tokens: 8.8 + 19.2 = 28 micro-USD.
func TestASettledCallAddsItsCostToTheTask(t *testing.T) {
	db, v := testkit.Open(t)
	saveKey(t, db, v, "openai", testServerHost)
	providerURL, _ := testkit.Provider(t, http.StatusOK, testkit.Fixture(t, "openai_usage.sse"))
	testkit.Set(t, db, "openai_base_url", providerURL)
	engine := testkit.StartEngine(t, db, v)

	runID := submit(t, engine, "hi")
	waitTerminal(t, engine, runID)

	if spent := value[int](t, db, `SELECT spent_usd_micros FROM tasks`); spent != 28 {
		t.Errorf("task spent %d micro-USD, want 28", spent)
	}
	if capMicros := value[int](t, db, `SELECT cap_usd_micros FROM tasks`); capMicros != 2_000_000 {
		t.Errorf("task cap %d micro-USD, want the default $2", capMicros)
	}
}

// 22 input and 16 output tokens at $0.50 and $2 per million tokens: 11 + 32 = 43 micro-USD.
func TestAnUnlistedModelIsBilledAtTheCustomRates(t *testing.T) {
	db, v := testkit.Open(t)
	saveKey(t, db, v, "openai", testServerHost)
	testkit.Set(t, db, "openai_model", "fake-model")
	testkit.Set(t, db, "custom_input_usd_per_m", "0.5")
	testkit.Set(t, db, "custom_output_usd_per_m", "2")
	providerURL, _ := testkit.Provider(t, http.StatusOK, testkit.Fixture(t, "openai_usage.sse"))
	testkit.Set(t, db, "openai_base_url", providerURL)
	engine := testkit.StartEngine(t, db, v)

	runID := submit(t, engine, "hi")
	_, state := waitTerminal(t, engine, runID)

	if state != run.Succeeded {
		t.Fatalf("state = %q, want succeeded", state)
	}
	if spent := value[int](t, db, `SELECT spent_usd_micros FROM tasks`); spent != 43 {
		t.Errorf("task spent %d micro-USD, want 43", spent)
	}
}
