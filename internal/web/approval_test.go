package web_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/rickdaalhuizen/xot/internal/run"
	"github.com/rickdaalhuizen/xot/internal/testkit"
	"github.com/rickdaalhuizen/xot/internal/tool"
)

func TestAnApprovalIsListedAndDecidedOverHTTP(t *testing.T) {
	providerURL, _ := testkit.ScriptedProvider(t,
		testkit.Fixture(t, "openai_tool_call.sse"), testkit.Fixture(t, "openai_basic.sse"))
	ran := make(chan struct{}, 2)
	a := start(t, providerURL, tool.Tool{
		Name:        "get_weather",
		Description: "Get the current weather in a given location",
		Schema:      json.RawMessage(`{"type":"object","properties":{"location":{"type":"string"}},"required":["location"]}`),
		Effect:      tool.SideEffecting,
		Run: func(context.Context, json.RawMessage) (string, error) {
			ran <- struct{}{}
			return "15 C", nil
		},
	})
	startRun(t, a)

	var pending []run.Approval
	deadline := time.Now().Add(5 * time.Second)
	for len(pending) == 0 && time.Now().Before(deadline) {
		status, body := request(t, a.client, "GET", a.url+"/api/approvals", "")
		if status != http.StatusOK {
			t.Fatalf("GET /api/approvals = %d %s, want 200", status, body)
		}
		if err := json.Unmarshal([]byte(body), &pending); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(pending) != 1 || pending[0].ToolName != "get_weather" {
		t.Fatalf("pending approvals = %+v, want the one get_weather call", pending)
	}
	select {
	case <-ran:
		t.Fatal("the tool ran before the approval")
	default:
	}

	url := a.url + "/api/approvals/1/decision"
	if status, _ := request(t, a.client, "POST", url, `{"decision":"maybe"}`); status != http.StatusBadRequest {
		t.Errorf("an unknown decision = %d, want 400", status)
	}
	if status, _ := request(t, a.client, "POST", a.url+"/api/approvals/99/decision", `{"decision":"approve"}`); status != http.StatusNotFound {
		t.Errorf("an unknown approval = %d, want 404", status)
	}
	if status, body := request(t, a.client, "POST", url, `{"decision":"approve"}`); status != http.StatusNoContent {
		t.Fatalf("approve = %d %s, want 204", status, body)
	}
	select {
	case <-ran:
	case <-time.After(5 * time.Second):
		t.Fatal("the tool did not run after the approval")
	}
	if status, _ := request(t, a.client, "POST", url, `{"decision":"approve"}`); status != http.StatusConflict {
		t.Errorf("a second decision = %d, want 409", status)
	}
}
