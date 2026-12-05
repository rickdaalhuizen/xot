package run_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/rickdaalhuizen/xot/internal/run"
	"github.com/rickdaalhuizen/xot/internal/testkit"
	"github.com/rickdaalhuizen/xot/internal/tool"
)

const weatherSchema = `{"type":"object","properties":{"location":{"type":"string"}},"required":["location"]}`

func effectOf(sideEffect bool) tool.Effect {
	if sideEffect {
		return tool.SideEffecting
	}
	return tool.ReadOnly
}

func weatherTool(sideEffect bool, calls *[]string) tool.Tool {
	return tool.Tool{
		Name:        "get_weather",
		Description: "Get the current weather in a given location",
		Schema:      json.RawMessage(weatherSchema),
		Effect:      effectOf(sideEffect),
		Run: func(_ context.Context, input json.RawMessage) (string, error) {
			*calls = append(*calls, string(input))
			return "15 C", nil
		},
	}
}

type wireMessage struct {
	Role       string `json:"role"`
	Content    string `json:"content"`
	ToolCallID string `json:"tool_call_id"`
	ToolCalls  []struct {
		ID       string `json:"id"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	} `json:"tool_calls"`
}

type wireRequest struct {
	Messages []wireMessage `json:"messages"`
	Tools    []struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	} `json:"tools"`
}

func decodeWire(t *testing.T, body []byte) wireRequest {
	t.Helper()
	var request wireRequest
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatal(err)
	}
	return request
}

func TestAToolCallRunsAndItsResultGoesBackInThePublishedShape(t *testing.T) {
	providerURL, requestBodies := testkit.ScriptedProvider(t,
		testkit.Fixture(t, "openai_tool_call.sse"), testkit.Fixture(t, "openai_usage.sse"))
	db, v := testkit.Open(t)
	saveKey(t, db, v, "openai", testServerHost)
	var calls []string
	testkit.Set(t, db, "openai_base_url", providerURL)
	engine := testkit.StartEngine(t, db, v, weatherTool(false, &calls))

	runID := submit(t, engine, "What is the weather in San Francisco?")
	events, state := waitTerminal(t, engine, runID)

	if state != run.Succeeded {
		t.Fatalf("run ended %s, want succeeded: %+v", state, events)
	}
	if len(calls) != 1 {
		t.Fatalf("get_weather ran %d times, want 1", len(calls))
	}
	var input struct {
		Location string `json:"location"`
	}
	if err := json.Unmarshal([]byte(calls[0]), &input); err != nil || input.Location != "San Francisco, CA" {
		t.Errorf("tool input = %s, want location San Francisco, CA", calls[0])
	}

	bodies := requestBodies()
	if len(bodies) != 2 {
		t.Fatalf("provider saw %d requests, want 2", len(bodies))
	}
	first := decodeWire(t, bodies[0])
	if len(first.Tools) != 1 || first.Tools[0].Function.Name != "get_weather" {
		t.Errorf("first request tools = %+v, want get_weather", first.Tools)
	}
	second := decodeWire(t, bodies[1])
	if len(second.Messages) != 4 || second.Messages[0].Role != "system" || second.Messages[1].Role != "user" {
		t.Fatalf("second request messages are wrong: %s", bodies[1])
	}
	assistant := second.Messages[2]
	if assistant.Role != "assistant" || assistant.Content != "Let me check the weather." ||
		len(assistant.ToolCalls) != 1 || assistant.ToolCalls[0].ID != "call_9f2c" ||
		assistant.ToolCalls[0].Function.Name != "get_weather" {
		t.Errorf("assistant message = %+v, want the text and the published tool call", assistant)
	}
	result := second.Messages[3]
	if result.Role != "tool" || result.ToolCallID != "call_9f2c" || result.Content != "15 C" {
		t.Errorf("tool message = %+v, want the 15 C result for call_9f2c", result)
	}

	kinds := map[string]int{}
	var deltas strings.Builder
	for _, e := range events {
		kinds[e.Kind]++
		if e.Kind == "text_delta" {
			var p struct{ Text string }
			if err := json.Unmarshal([]byte(e.Payload), &p); err != nil {
				t.Fatal(err)
			}
			deltas.WriteString(p.Text)
		}
	}
	if kinds["tool_use"] != 1 || kinds["tool_result"] != 1 {
		t.Errorf("event kinds = %v, want one tool_use and one tool_result", kinds)
	}
	wantReply := "Let me check the weather.\n\n" + "我是来自阿里云的大规模语言模型，我叫千问。"
	if deltas.String() != wantReply {
		t.Errorf("replayed deltas = %q, want %q", deltas.String(), wantReply)
	}
	if got := value[string](t, db, `SELECT m.body FROM messages m JOIN runs r ON r.task_id = m.task_id
		WHERE r.id = ? AND m.role = 'assistant'`, runID); got != wantReply {
		t.Errorf("stored reply = %q, want %q", got, wantReply)
	}
	if got := value[int64](t, db, `SELECT count(*) FROM usage_calls WHERE run_id = ?`, runID); got != 2 {
		t.Errorf("usage_calls rows = %d, want one per model call (2)", got)
	}
}

func TestAnUnknownToolGivesTheModelAnErrorResult(t *testing.T) {
	providerURL, requestBodies := testkit.ScriptedProvider(t,
		testkit.Fixture(t, "openai_tool_call.sse"), testkit.Fixture(t, "openai_basic.sse"))
	db, v := testkit.Open(t)
	saveKey(t, db, v, "openai", testServerHost)
	testkit.Set(t, db, "openai_base_url", providerURL)
	engine := testkit.StartEngine(t, db, v)

	_, state := waitTerminal(t, engine, submit(t, engine, "weather"))

	if state != run.Succeeded {
		t.Fatalf("run ended %s, want succeeded", state)
	}
	second := decodeWire(t, requestBodies()[1])
	if len(second.Messages) != 4 || second.Messages[3].Role != "tool" || !strings.Contains(second.Messages[3].Content, "get_weather") {
		t.Errorf("tool message = %+v, want an error naming get_weather", second.Messages[3])
	}
}

func TestTheToolLoopStopsAfterEightRounds(t *testing.T) {
	providerURL, requestBodies := testkit.ScriptedProvider(t, testkit.Fixture(t, "openai_tool_call.sse"))
	db, v := testkit.Open(t)
	saveKey(t, db, v, "openai", testServerHost)
	var calls []string
	testkit.Set(t, db, "openai_base_url", providerURL)
	engine := testkit.StartEngine(t, db, v, weatherTool(false, &calls))

	events, state := waitTerminal(t, engine, submit(t, engine, "weather"))

	if state != run.Failed {
		t.Fatalf("run ended %s, want failed", state)
	}
	if got := len(requestBodies()); got != 8 {
		t.Errorf("provider saw %d requests, want 8", got)
	}
	if reason := failureReason(t, events); !strings.Contains(reason, "8 rounds") {
		t.Errorf("failure reason = %q, want it to name the 8 rounds", reason)
	}
	if got := value[int64](t, db, `SELECT count(*) FROM usage_calls`); got != 8 {
		t.Errorf("usage_calls rows = %d, want 8", got)
	}
	if len(calls) != 7 {
		t.Errorf("the tool ran %d times, want 7: the eighth reply's call has no round left to report its result", len(calls))
	}
}
