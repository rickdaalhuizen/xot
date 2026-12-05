package provider_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rickdaalhuizen/xot/internal/provider"
	"github.com/rickdaalhuizen/xot/internal/testkit"
)

var whoAreYou = provider.Request{
	Model:     "qwen4-max",
	Messages:  []provider.Message{{Role: "user", Content: "你是谁？"}},
	MaxTokens: 256,
}

func collect(url string, req provider.Request) ([]string, provider.Result, error) {
	var texts []string
	result, err := provider.StreamOpenAI(context.Background(), url, "sk-test-key", req, time.Minute, func(text string) error {
		texts = append(texts, text)
		return nil
	})
	return texts, result, err
}

func send(t *testing.T, basePath, fixture string, req provider.Request) (*http.Request, []byte) {
	t.Helper()
	reply := testkit.Fixture(t, fixture)
	var received *http.Request
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received = r
		body, _ = io.ReadAll(r.Body)
		w.Write(reply)
	}))
	_, _, err := collect(srv.URL+basePath, req)
	srv.Close()
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	return received, body
}

func sameJSON(t *testing.T, body []byte, published string) {
	t.Helper()
	var got, want any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("request body is not JSON: %v", err)
	}
	if err := json.Unmarshal([]byte(published), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("request body = %s, want %s", body, published)
	}
}

func TestOpenAIRequestFollowsThePublishedFormat(t *testing.T) {
	r, body := send(t, "/compatible-mode/v1", "openai_basic.sse", whoAreYou)

	if r.Method != "POST" || r.URL.Path != "/compatible-mode/v1/chat/completions" {
		t.Errorf("request = %s %s, want POST /compatible-mode/v1/chat/completions", r.Method, r.URL.Path)
	}
	for name, want := range map[string]string{
		"Authorization": "Bearer sk-test-key",
		"Content-Type":  "application/json",
	} {
		if got := r.Header.Get(name); got != want {
			t.Errorf("header %s = %q, want %q", name, got, want)
		}
	}
	sameJSON(t, body, `{"model":"qwen4-max","messages":[{"role":"user","content":"你是谁？"}],"max_tokens":256,"stream":true,"stream_options":{"include_usage":true}}`)
}

func TestOpenAISystemPromptIsTheFirstMessage(t *testing.T) {
	req := whoAreYou
	req.System = "You are a helpful assistant."

	_, body := send(t, "/compatible-mode/v1", "openai_basic.sse", req)

	sameJSON(t, body, `{"model":"qwen4-max","messages":[{"role":"system","content":"You are a helpful assistant."},{"role":"user","content":"你是谁？"}],"max_tokens":256,"stream":true,"stream_options":{"include_usage":true}}`)
}

func TestOpenAIStreamsFollowThePublishedOutput(t *testing.T) {
	deltas := []string{"我是", "来自", "阿里", "云的大规模语言模型", "，我叫千问。"}
	cases := map[string]provider.Usage{
		"openai_basic.sse": {},
		"openai_usage.sse": {InputTokens: 22, OutputTokens: 16},
	}
	for fixture, wantUsage := range cases {
		url, _ := testkit.Provider(t, http.StatusOK, testkit.Fixture(t, fixture))
		texts, result, err := collect(url, whoAreYou)
		if err != nil {
			t.Errorf("%s: %v", fixture, err)
			continue
		}
		if !slices.Equal(texts, deltas) {
			t.Errorf("%s: texts = %q, want %q", fixture, texts, deltas)
		}
		if result.Usage != wantUsage {
			t.Errorf("%s: usage = %+v, want %+v", fixture, result.Usage, wantUsage)
		}
	}
}

func TestOpenAIFailuresBecomeErrorsThatKeepTheReportedUsage(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		body     []byte
		mentions []string
		usage    provider.Usage
	}{
		{"published 401 body", http.StatusUnauthorized, testkit.Fixture(t, "openai_invalid_key.json"),
			[]string{"401", "invalid_api_key", "Incorrect API key provided."}, provider.Usage{}},
		{"502 from a proxy", http.StatusBadGateway, []byte("<html>Bad Gateway</html>"), []string{"502"}, provider.Usage{}},
		{"stream cut before [DONE]", http.StatusOK, testkit.Before(t, testkit.Fixture(t, "openai_basic.sse"), "data: [DONE]"), nil, provider.Usage{}},
		{"stream cut after the usage chunk", http.StatusOK, testkit.Before(t, testkit.Fixture(t, "openai_usage.sse"), "data: [DONE]"), nil,
			provider.Usage{InputTokens: 22, OutputTokens: 16}},
	}
	for _, c := range cases {
		url, _ := testkit.Provider(t, c.status, c.body)
		_, got, err := collect(url, whoAreYou)
		if err == nil {
			t.Errorf("%s: no error", c.name)
			continue
		}
		for _, want := range c.mentions {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: error %q does not mention %q", c.name, err, want)
			}
		}
		if got.Usage != c.usage {
			t.Errorf("%s: usage = %+v, want %+v", c.name, got.Usage, c.usage)
		}
	}
}

func TestOpenAIStopReasonFollowsThePublishedValues(t *testing.T) {
	openai := testkit.Fixture(t, "openai_basic.sse")
	cases := []struct {
		name string
		body []byte
		want string
	}{
		{"stop", openai, "end_turn"},
		{"length", testkit.Swap(t, openai, `"finish_reason":"stop"`, `"finish_reason":"length"`), "max_tokens"},
		{"tool_calls", testkit.Swap(t, openai, `"finish_reason":"stop"`, `"finish_reason":"tool_calls"`), "tool_use"},
	}
	for _, c := range cases {
		url, _ := testkit.Provider(t, http.StatusOK, c.body)
		_, got, err := collect(url, whoAreYou)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got.StopReason != c.want {
			t.Errorf("%s: stop reason = %q, want %q", c.name, got.StopReason, c.want)
		}
	}
}

func TestOpenAIRequestCarriesToolsAndToolExchanges(t *testing.T) {
	req := provider.Request{
		Model: "qwen4-max",
		Tools: []provider.Tool{{Name: "get_current_weather", Description: "Get the weather",
			InputSchema: []byte(`{"type":"object","properties":{"location":{"type":"string"}},"required":["location"]}`)}},
		Messages: []provider.Message{
			{Role: "user", Content: "Weather in Boston?"},
			{Role: "assistant", ToolUses: []provider.ToolUse{{ID: "call_abc123", Name: "get_current_weather", Input: []byte(`{"location":"Boston, MA"}`)}}},
			{Role: "user", ToolResults: []provider.ToolResult{{ToolUseID: "call_abc123", Content: "22C"}}},
		},
		MaxTokens: 256,
	}

	_, body := send(t, "/v1", "openai_basic.sse", req)

	sameJSON(t, body, `{"model":"qwen4-max","max_tokens":256,"stream":true,"stream_options":{"include_usage":true},
		"tools":[{"type":"function","function":{"name":"get_current_weather","description":"Get the weather",
			"parameters":{"type":"object","properties":{"location":{"type":"string"}},"required":["location"]}}}],
		"messages":[
			{"role":"user","content":"Weather in Boston?"},
			{"role":"assistant","content":null,"tool_calls":[{"id":"call_abc123","type":"function","function":{"name":"get_current_weather","arguments":"{\"location\":\"Boston, MA\"}"}}]},
			{"role":"tool","tool_call_id":"call_abc123","content":"22C"}]}`)
}

func TestOpenAIParsesAToolCallSplitAcrossChunks(t *testing.T) {
	url, _ := testkit.Provider(t, http.StatusOK, testkit.Fixture(t, "openai_tool_call.sse"))
	texts, result, err := collect(url, whoAreYou)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if got, want := strings.Join(texts, ""), "Let me check the weather."; got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
	if result.StopReason != "tool_use" {
		t.Errorf("stop reason = %q, want tool_use", result.StopReason)
	}
	want := []provider.ToolUse{{ID: "call_9f2c", Name: "get_weather", Input: json.RawMessage(`{"location": "San Francisco, CA"}`)}}
	if !reflect.DeepEqual(result.ToolUses, want) {
		t.Errorf("tool uses = %+v, want %+v", result.ToolUses, want)
	}
	if result.Usage != (provider.Usage{InputTokens: 58, OutputTokens: 24}) {
		t.Errorf("usage = %+v", result.Usage)
	}
}

func TestOpenAIStreamedToolCallsAreAssembledByIndex(t *testing.T) {
	stream := `data: {"choices":[{"index":0,"delta":{"role":"assistant","content":"Checking."},"finish_reason":null}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"get_current_weather","arguments":""}}]},"finish_reason":null}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"location\":"}}]},"finish_reason":null}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"clock_now","arguments":"{}"}}]},"finish_reason":null}]}

data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Boston\"}"}}]},"finish_reason":null}]}

data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

data: {"choices":[],"usage":{"prompt_tokens":30,"completion_tokens":12,"total_tokens":42}}

data: [DONE]

`
	url, _ := testkit.Provider(t, http.StatusOK, []byte(stream))
	texts, result, err := collect(url, whoAreYou)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(texts, []string{"Checking."}) {
		t.Errorf("texts = %q", texts)
	}
	if result.StopReason != "tool_use" {
		t.Errorf("stop reason = %q, want tool_use", result.StopReason)
	}
	want := []provider.ToolUse{
		{ID: "call_a", Name: "get_current_weather", Input: []byte(`{"location":"Boston"}`)},
		{ID: "call_b", Name: "clock_now", Input: []byte(`{}`)},
	}
	if !reflect.DeepEqual(result.ToolUses, want) {
		t.Errorf("tool uses = %+v, want %+v", result.ToolUses, want)
	}
	if result.Usage != (provider.Usage{InputTokens: 30, OutputTokens: 12}) {
		t.Errorf("usage = %+v", result.Usage)
	}
}

func TestOpenAIToolCallWithBrokenArgumentsFailsTheStream(t *testing.T) {
	stream := `data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"clock_now","arguments":"{\"x\":"}}]},"finish_reason":null}]}

data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

data: [DONE]

`
	url, _ := testkit.Provider(t, http.StatusOK, []byte(stream))
	if _, _, err := collect(url, whoAreYou); err == nil {
		t.Error("no error for arguments that are not JSON")
	}
}

func TestAStalledProviderEndsAtTheIdleTimeout(t *testing.T) {
	fixture := testkit.Fixture(t, "openai_basic.sse")
	for name, sent := range map[string][]byte{"before the headers": nil, "mid-stream": fixture[:len(fixture)/2]} {
		released := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if len(sent) > 0 {
				w.Write(sent)
				w.(http.Flusher).Flush()
			}
			select {
			case <-r.Context().Done():
			case <-released:
			}
		}))

		done := make(chan error, 1)
		go func() {
			_, err := provider.StreamOpenAI(context.Background(), srv.URL, "sk-test-key", whoAreYou, 50*time.Millisecond, func(string) error { return nil })
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "50ms") {
				t.Errorf("stalled %s: err = %v, want an error that names the 50ms idle timeout", name, err)
			}
		case <-time.After(2 * time.Second):
			t.Errorf("stalled %s: still waiting after 2s with an idle timeout of 50ms", name)
		}
		close(released)
		srv.Close()
	}
}

func TestASlowStreamThatKeepsSendingIsNotCutOff(t *testing.T) {
	const idleTimeout = 300 * time.Millisecond
	events := bytes.SplitAfter(testkit.Fixture(t, "openai_basic.sse"), []byte("\n\n"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, event := range events {
			time.Sleep(60 * time.Millisecond)
			w.Write(event)
			w.(http.Flusher).Flush()
		}
	}))
	defer srv.Close()

	start := time.Now()
	_, err := provider.StreamOpenAI(context.Background(), srv.URL, "sk-test-key", whoAreYou, idleTimeout, func(string) error { return nil })
	elapsed := time.Since(start)

	if elapsed <= idleTimeout {
		t.Fatalf("the stream took %s, not longer than the idle timeout of %s", elapsed, idleTimeout)
	}
	if err != nil {
		t.Errorf("err = %v after %s of a stream that never paused for %s", err, elapsed, idleTimeout)
	}
}

func TestTheKeyDoesNotFollowARedirectToAnotherHost(t *testing.T) {
	elsewhere, requestsElsewhere := testkit.Provider(t, http.StatusOK, testkit.Fixture(t, "openai_basic.sse"))
	redirecting := httptest.NewServer(http.RedirectHandler(elsewhere, http.StatusTemporaryRedirect))
	defer redirecting.Close()

	_, _, err := collect(redirecting.URL, whoAreYou)

	if err == nil || !strings.Contains(err.Error(), "307") {
		t.Errorf("err = %v, want an error that mentions status 307", err)
	}
	if got := requestsElsewhere(); len(got) != 0 {
		t.Errorf("the redirect target received %d requests, want 0", len(got))
	}
}

func TestCallbackErrorStopsTheStream(t *testing.T) {
	url, _ := testkit.Provider(t, http.StatusOK, testkit.Fixture(t, "openai_basic.sse"))
	stop := errors.New("stop")
	calls := 0

	_, err := provider.StreamOpenAI(context.Background(), url, "sk-test-key", whoAreYou, time.Minute, func(string) error {
		calls++
		return stop
	})
	if !errors.Is(err, stop) {
		t.Errorf("err = %v, want the callback's error", err)
	}
	if calls != 1 {
		t.Errorf("callback ran %d times, want 1", calls)
	}
}
