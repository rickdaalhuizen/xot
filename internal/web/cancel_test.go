package web_test

import (
	"bufio"
	"bytes"
	"io"
	"net/http"
	"testing"

	"github.com/rickdaalhuizen/xot/internal/testkit"
)

func startRun(t *testing.T, a app) {
	t.Helper()
	if status, body := request(t, a.client, "PUT", a.url+"/api/credentials/openai",
		`{"allowed_host":"127.0.0.1","secret":"sk-test-key"}`); status != http.StatusNoContent {
		t.Fatalf("saving the key = %d %s, want 204", status, body)
	}
	if status, body := request(t, a.client, "POST", a.url+"/api/messages", `{"body":"Hello"}`); status != http.StatusOK {
		t.Fatalf("POST /api/messages = %d %s, want 200", status, body)
	}
}

func TestCancelEndsARunningRunAndItsStream(t *testing.T) {
	providerURL, _ := testkit.PausingProvider(t, testkit.Fixture(t, "openai_basic.sse"))
	a := start(t, providerURL)
	startRun(t, a)

	live, err := a.client.Get(a.url + "/api/runs/1/events")
	if err != nil {
		t.Fatal(err)
	}
	defer live.Body.Close()
	reader := bufio.NewReader(live.Body)
	var received []byte
	for !bytes.HasSuffix(received, []byte("data: {\"text\":\"我是\"}\n\n")) {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("no first delta while the provider is still paused: %v after %q", err, received)
		}
		received = append(received, line...)
	}

	if status, body := request(t, a.client, "POST", a.url+"/api/runs/1/cancel", ""); status != http.StatusNoContent {
		t.Fatalf("cancel = %d %s, want 204", status, body)
	}

	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("reading the rest of the stream: %v", err)
	}
	if want := []byte("event: state\ndata: {\"state\":\"cancelled\"}\n\n"); !bytes.HasSuffix(rest, want) {
		t.Errorf("the stream ended with %q, want it to end with %q", rest, want)
	}
}

func TestCancelRefusesAFinishedRunAndReportsAnUnknownOne(t *testing.T) {
	providerURL, _ := testkit.Provider(t, http.StatusOK, testkit.Fixture(t, "openai_basic.sse"))
	a := start(t, providerURL)
	startRun(t, a)
	if status, body := request(t, a.client, "GET", a.url+"/api/runs/1/events", ""); status != http.StatusOK {
		t.Fatalf("GET events = %d %s, want 200 once the run ended", status, body)
	}

	for path, want := range map[string]int{
		"/api/runs/1/cancel":   http.StatusConflict,
		"/api/runs/999/cancel": http.StatusNotFound,
		"/api/runs/x/cancel":   http.StatusBadRequest,
	} {
		if status, _ := request(t, a.client, "POST", a.url+path, ""); status != want {
			t.Errorf("POST %s = %d, want %d", path, status, want)
		}
	}
}
