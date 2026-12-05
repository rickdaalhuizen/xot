package web_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rickdaalhuizen/xot/internal/fetch"
	"github.com/rickdaalhuizen/xot/internal/oauth"
	"github.com/rickdaalhuizen/xot/internal/outlook"
	"github.com/rickdaalhuizen/xot/internal/run"
	"github.com/rickdaalhuizen/xot/internal/store"
	"github.com/rickdaalhuizen/xot/internal/testkit"
	"github.com/rickdaalhuizen/xot/internal/tool"
	"github.com/rickdaalhuizen/xot/internal/vault"
	"github.com/rickdaalhuizen/xot/internal/web"
)

const unusedProviderURL = "http://127.0.0.1"

type app struct {
	url, token string
	client     *http.Client
	db         *store.DB
	vault      *vault.Vault
	engine     *run.Engine
	mail       *outlook.Service
}

func anonymous() *http.Client {
	return &http.Client{Timeout: 10 * time.Second}
}

func start(t *testing.T, providerURL string, tools ...tool.Tool) app {
	t.Helper()
	db, v := testkit.Open(t)
	testkit.Set(t, db, "openai_base_url", providerURL)
	engine := testkit.StartEngine(t, db, v, tools...)
	return serve(t, db, v, engine, outlook.New(db, v, oauth.Client{}, fetch.Client{}))
}

func serve(t *testing.T, db *store.DB, v *vault.Vault, engine *run.Engine, mail *outlook.Service) app {
	t.Helper()
	handler, token, err := web.New(context.Background(), db, v, engine, mail, false)
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := anonymous()
	client.Jar = jar
	if status, body := request(t, client, "POST", srv.URL+"/api/login", loginBody(token)); status != http.StatusNoContent {
		t.Fatalf("login = %d %s, want 204", status, body)
	}
	return app{srv.URL, token, client, db, v, engine, mail}
}

func loginBody(token string) string {
	return `{"token":"` + token + `"}`
}

func request(t *testing.T, client *http.Client, method, url, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	return resp.StatusCode, string(got)
}

func TestTheLoginTokenIsIssuedOnlyOnTheFirstStart(t *testing.T) {
	a := start(t, unusedProviderURL)

	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(a.token) {
		t.Errorf("first start returned a token of %d characters, want 256 bits as 64 hex characters", len(a.token))
	}

	restarted, token, err := web.New(context.Background(), a.db, a.vault, a.engine, a.mail, false)
	if err != nil {
		t.Fatalf("second web.New: %v", err)
	}
	if token != "" {
		t.Error("second start issued a token again")
	}
	srv := httptest.NewServer(restarted)
	defer srv.Close()
	if status, _ := request(t, anonymous(), "POST", srv.URL+"/api/login", loginBody(a.token)); status != http.StatusNoContent {
		t.Errorf("login with the first token after a restart = %d, want 204", status)
	}
}

func TestTheAPIOpensWithoutALoginOnlyWhenAuthIsOff(t *testing.T) {
	for _, noAuth := range []bool{false, true} {
		db, v := testkit.Open(t)
		testkit.Set(t, db, "openai_base_url", unusedProviderURL)
		engine := testkit.StartEngine(t, db, v)
		handler, _, err := web.New(context.Background(), db, v, engine, outlook.New(db, v, oauth.Client{}, fetch.Client{}), noAuth)
		if err != nil {
			t.Fatalf("web.New: %v", err)
		}
		srv := httptest.NewServer(handler)
		defer srv.Close()

		want := http.StatusUnauthorized
		if noAuth {
			want = http.StatusOK
		}
		if status, body := request(t, anonymous(), "GET", srv.URL+"/api/messages", ""); status != want {
			t.Errorf("noAuth=%v: GET /api/messages without a cookie = %d %s, want %d", noAuth, status, body, want)
		}
	}
}

const outlookDeviceJSON =`{"device_code":"DEV-1","user_code":"ABCD-1234","verification_uri":"https://microsoft.com/devicelogin","expires_in":900,"interval":1}`

func outlookApp(t *testing.T, login oauth.Client, clientID string) app {
	t.Helper()
	db, v := testkit.Open(t)
	testkit.Set(t, db, "openai_base_url", unusedProviderURL)
	testkit.Set(t, db, "outlook_client_id", clientID)
	engine := testkit.StartEngine(t, db, v)
	return serve(t, db, v, engine, outlook.New(db, v, login, fetch.Client{}))
}

func TestOutlookStatusIsNotConnectedBeforeSignIn(t *testing.T) {
	a := outlookApp(t, oauth.Client{}, "test-client")

	status, body := request(t, a.client, "GET", a.url+"/api/outlook", "")
	if status != http.StatusOK {
		t.Fatalf("GET /api/outlook = %d %s, want 200", status, body)
	}
	var st outlook.Status
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		t.Fatal(err)
	}
	if st.Connected || st.Pending {
		t.Errorf("status = %+v, want neither connected nor pending", st)
	}
}

func TestOutlookConnectWithoutClientIDIsBadRequest(t *testing.T) {
	a := outlookApp(t, oauth.Client{}, "")

	if status, body := request(t, a.client, "POST", a.url+"/api/outlook/connect", ""); status != http.StatusBadRequest {
		t.Errorf("POST /api/outlook/connect = %d %s, want 400", status, body)
	}
}

func TestOutlookConnectWhilePendingIsConflict(t *testing.T) {
	login := testkit.MicrosoftLogin(t, []byte(outlookDeviceJSON),
		[]testkit.Reply{{Status: http.StatusBadRequest, Body: []byte(`{"error":"authorization_pending"}`)}}, testkit.Reply{})
	a := outlookApp(t, login, "test-client")

	status, body := request(t, a.client, "POST", a.url+"/api/outlook/connect", "")
	if status != http.StatusOK {
		t.Fatalf("first connect = %d %s, want 200", status, body)
	}
	var st outlook.Status
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		t.Fatal(err)
	}
	if st.UserCode != "ABCD-1234" {
		t.Errorf("user code = %q, want ABCD-1234", st.UserCode)
	}
	if status, body := request(t, a.client, "POST", a.url+"/api/outlook/connect", ""); status != http.StatusConflict {
		t.Errorf("second connect = %d %s, want 409", status, body)
	}
}

func TestLoginExchangesTheTokenForAStrictHttpOnlyCookie(t *testing.T) {
	a := start(t, unusedProviderURL)
	client := anonymous()

	if status, _ := request(t, client, "POST", a.url+"/api/login", loginBody(strings.Repeat("0", 64))); status != http.StatusUnauthorized {
		t.Errorf("login with a wrong token = %d, want 401", status)
	}

	resp, err := client.Post(a.url+"/api/login", "application/json", strings.NewReader(loginBody(a.token)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("login = %d, want 204", resp.StatusCode)
	}
	cookies := resp.Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Errorf("login set cookies %v, want one HttpOnly SameSite=Strict cookie", cookies)
	}
}

func TestOnlyTheCookieOpensTheAPI(t *testing.T) {
	a := start(t, unusedProviderURL)

	for _, route := range []struct{ method, path string }{
		{"GET", "/api/messages"},
		{"POST", "/api/messages"},
		{"GET", "/api/runs/1/events"},
		{"POST", "/api/runs/1/cancel"},
		{"GET", "/api/settings"},
		{"PUT", "/api/settings/openai_model"},
		{"PUT", "/api/credentials/openai"},
	} {
		if status, _ := request(t, anonymous(), route.method, a.url+route.path, `{}`); status != http.StatusUnauthorized {
			t.Errorf("%s %s without a cookie = %d, want 401", route.method, route.path, status)
		}
	}

	origin, err := url.Parse(a.url)
	if err != nil {
		t.Fatal(err)
	}
	forgedJar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	forgedJar.SetCookies(origin, []*http.Cookie{{Name: a.client.Jar.Cookies(origin)[0].Name, Value: strings.Repeat("0", 64)}})
	forged := anonymous()
	forged.Jar = forgedJar
	if status, _ := request(t, forged, "GET", a.url+"/api/messages", ""); status != http.StatusUnauthorized {
		t.Errorf("GET /api/messages with a forged cookie = %d, want 401", status)
	}

	page, err := anonymous().Get(a.url + "/")
	if err != nil {
		t.Fatal(err)
	}
	page.Body.Close()
	if contentType := page.Header.Get("Content-Type"); page.StatusCode != http.StatusOK || !strings.HasPrefix(contentType, "text/html") {
		t.Errorf("GET / = %d %s, want 200 text/html so the login form can load", page.StatusCode, contentType)
	}

	status, body := request(t, anonymous(), "GET", a.url+"/status", "")
	if status != http.StatusOK {
		t.Fatalf("GET /status = %d, want 200", status)
	}
	for _, want := range []string{"journal_mode: wal", "schema_version: 4"} {
		if !strings.Contains(body, want) {
			t.Errorf("status page does not show %q:\n%s", want, body)
		}
	}
}

func TestARunStreamsLiveAndReplaysAfterLastEventID(t *testing.T) {
	providerURL, release := testkit.PausingProvider(t, testkit.Fixture(t, "openai_basic.sse"))
	a := start(t, providerURL)
	golden := testkit.Fixture(t, "run_basic.golden.sse")

	if status, body := request(t, a.client, "PUT", a.url+"/api/credentials/openai",
		`{"allowed_host":"127.0.0.1","secret":"sk-test-key"}`); status != http.StatusNoContent {
		t.Fatalf("saving the key = %d %s, want 204", status, body)
	}

	status, body := request(t, a.client, "POST", a.url+"/api/messages", `{"body":"Hello"}`)
	var posted struct {
		RunID int64 `json:"run_id"`
	}
	if err := json.Unmarshal([]byte(body), &posted); err != nil || status != http.StatusOK || posted.RunID != 1 {
		t.Fatalf("POST /api/messages = %d %s, want 200 with run_id 1", status, body)
	}

	live, err := a.client.Get(a.url + "/api/runs/1/events")
	if err != nil {
		t.Fatal(err)
	}
	defer live.Body.Close()
	if got := live.Header.Get("Content-Type"); live.StatusCode != http.StatusOK || got != "text/event-stream" {
		t.Fatalf("GET events = %d %s, want 200 text/event-stream", live.StatusCode, got)
	}
	reader := bufio.NewReader(live.Body)
	var received []byte
	for !bytes.HasSuffix(received, []byte("data: {\"text\":\"我是\"}\n\n")) {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("no first delta while the provider is still paused: %v after %q", err, received)
		}
		received = append(received, line...)
	}
	release()
	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("reading the rest of the stream: %v", err)
	}
	if received = append(received, rest...); !bytes.Equal(received, golden) {
		t.Errorf("live stream =\n%s\nwant\n%s", received, golden)
	}

	replayRequest, err := http.NewRequest("GET", a.url+"/api/runs/1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	replayRequest.Header.Set("Last-Event-ID", "2")
	replay, err := a.client.Do(replayRequest)
	if err != nil {
		t.Fatal(err)
	}
	defer replay.Body.Close()
	replayed, err := io.ReadAll(replay.Body)
	if err != nil {
		t.Fatal(err)
	}
	if want := golden[bytes.Index(golden, []byte("id: 3\n")):]; !bytes.Equal(replayed, want) {
		t.Errorf("replay after Last-Event-ID 2 =\n%s\nwant\n%s", replayed, want)
	}

	if status, _ := request(t, a.client, "GET", a.url+"/api/runs/999/events", ""); status != http.StatusNotFound {
		t.Errorf("events of an unknown run = %d, want 404", status)
	}

	type message struct {
		Role  string `json:"role"`
		Body  string `json:"body"`
		RunID int64  `json:"run_id"`
	}
	var thread []message
	status, body = request(t, a.client, "GET", a.url+"/api/messages", "")
	if err := json.Unmarshal([]byte(body), &thread); err != nil || status != http.StatusOK {
		t.Fatalf("GET /api/messages = %d %s (%v)", status, body, err)
	}
	if want := []message{{"user", "Hello", 1}, {"assistant", "我是来自阿里云的大规模语言模型，我叫千问。", 1}}; !slices.Equal(thread, want) {
		t.Errorf("thread = %+v, want %+v", thread, want)
	}
}

func TestAnEmptyThreadIsAnEmptyListAndAnEmptyMessageIsRejected(t *testing.T) {
	a := start(t, unusedProviderURL)

	if status, body := request(t, a.client, "GET", a.url+"/api/messages", ""); status != http.StatusOK || strings.TrimSpace(body) != "[]" {
		t.Errorf("GET /api/messages on an empty thread = %d %s, want 200 []", status, body)
	}
	if status, _ := request(t, a.client, "POST", a.url+"/api/messages", `{"body":""}`); status != http.StatusBadRequest {
		t.Errorf("POST /api/messages with an empty body = %d, want 400", status)
	}
}

func seedRun(t *testing.T, a app, state string) {
	t.Helper()
	for _, q := range []string{
		`INSERT INTO tasks (id, goal, status, cap_usd_micros, created_at_unix_ms) VALUES (1, 'g', 'open', 0, 1)`,
		`INSERT INTO messages (task_id, role, body, created_at_unix_ms) VALUES (1, 'user', 'hi', 1)`,
		`INSERT INTO runs (id, task_id, state, created_at_unix_ms) VALUES (1, 1, '` + state + `', 1)`,
		`INSERT INTO run_events (run_id, seq, kind, payload_json, created_at_unix_ms) VALUES (1, 1, 'text', '{}', 1)`,
		`INSERT INTO usage_calls (run_id, provider, model, input_tokens, cache_read_tokens, cache_write_tokens, output_tokens,
			reserved_usd_micros, cost_usd_micros, created_at_unix_ms) VALUES (1, 'p', 'm', 1, 0, 0, 1, 7, 7, 1)`,
	} {
		if _, err := a.db.Write.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

func count(t *testing.T, a app, table string) int {
	t.Helper()
	var n int
	if err := a.db.Read.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestClearingTheChatKeepsTheSpendLedger(t *testing.T) {
	a := start(t, unusedProviderURL)
	seedRun(t, a, "succeeded")

	if status, body := request(t, a.client, "POST", a.url+"/api/messages/clear", ""); status != http.StatusNoContent {
		t.Fatalf("clear = %d %s, want 204", status, body)
	}
	for _, table := range []string{"messages", "run_events", "approvals"} {
		if n := count(t, a, table); n != 0 {
			t.Errorf("%s has %d rows after clear, want 0", table, n)
		}
	}
	if n := count(t, a, "usage_calls"); n != 1 {
		t.Errorf("usage_calls has %d rows after clear, want 1", n)
	}
}

func TestTheChatCannotBeClearedWhileARunIsActive(t *testing.T) {
	for _, state := range []string{"queued", "running", "awaiting_approval"} {
		t.Run(state, func(t *testing.T) {
			a := start(t, unusedProviderURL)
			seedRun(t, a, state)

			if status, _ := request(t, a.client, "POST", a.url+"/api/messages/clear", ""); status != http.StatusConflict {
				t.Errorf("clear during %s = %d, want 409", state, status)
			}
			if n := count(t, a, "messages"); n != 1 {
				t.Errorf("messages has %d rows, want 1", n)
			}
		})
	}
}

func TestSavingACredentialTwiceKeepsOneSealedRow(t *testing.T) {
	a := start(t, unusedProviderURL)
	put := func(host, secret string) (int, string) {
		return request(t, a.client, "PUT", a.url+"/api/credentials/openai",
			`{"allowed_host":"`+host+`","secret":"`+secret+`"}`)
	}

	for _, secret := range []string{"sk-test-first", "sk-test-second"} {
		if status, body := put("api.openai.com", secret); status != http.StatusNoContent || body != "" {
			t.Fatalf("PUT credential = %d %q, want 204 with no body", status, body)
		}
	}

	rows, err := a.db.Read.Query(`SELECT allowed_host, nonce, ciphertext FROM credentials WHERE name = 'openai'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	saved := 0
	for rows.Next() {
		saved++
		var host string
		var nonce, ciphertext []byte
		if err := rows.Scan(&host, &nonce, &ciphertext); err != nil {
			t.Fatal(err)
		}
		if host != "api.openai.com" {
			t.Errorf("allowed_host = %q, want api.openai.com", host)
		}
		if bytes.Contains(ciphertext, []byte("sk-test-second")) {
			t.Error("the credentials table holds the secret in plaintext")
		}
		if secret, err := a.vault.Open(nonce, ciphertext); err != nil || string(secret) != "sk-test-second" {
			t.Errorf("vault opens the saved credential to %q, %v, want sk-test-second", secret, err)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if saved != 1 {
		t.Errorf("%d openai credentials after two saves, want 1", saved)
	}

	if status, _ := put("api.openai.com", ""); status != http.StatusBadRequest {
		t.Errorf("PUT credential with an empty secret = %d, want 400", status)
	}
	if status, _ := put("", "sk-test-third"); status != http.StatusBadRequest {
		t.Errorf("PUT credential with an empty host = %d, want 400", status)
	}
}

func TestTheChatIDSettingTakesOnlyANonZeroIntegerOrNothing(t *testing.T) {
	a := start(t, unusedProviderURL)
	cases := []struct {
		value  string
		status int
	}{
		{"", http.StatusNoContent},
		{"123456789", http.StatusNoContent},
		{"-1001234567890", http.StatusNoContent},
		{"0", http.StatusBadRequest},
		{"abc", http.StatusBadRequest},
		{"12 34", http.StatusBadRequest},
		{"1.5", http.StatusBadRequest},
		{"9223372036854775808", http.StatusBadRequest},
	}
	for _, c := range cases {
		if status, body := request(t, a.client, "PUT", a.url+"/api/settings/telegram_chat_id", `{"value":"`+c.value+`"}`); status != c.status {
			t.Errorf("PUT telegram_chat_id %q = %d %s, want %d", c.value, status, body, c.status)
		}
	}
}

func TestOnlyTheSettingsAreReadableAndWritable(t *testing.T) {
	a := start(t, unusedProviderURL)
	settings := func() map[string]string {
		t.Helper()
		status, body := request(t, a.client, "GET", a.url+"/api/settings", "")
		var got map[string]string
		if err := json.Unmarshal([]byte(body), &got); err != nil || status != http.StatusOK {
			t.Fatalf("GET /api/settings = %d %s (%v)", status, body, err)
		}
		return got
	}

	want := map[string]string{
		"openai_base_url":         unusedProviderURL,
		"openai_model":            testkit.Model,
		"custom_input_usd_per_m":  "",
		"custom_output_usd_per_m": "",
		"task_cap_usd":            "2",
		"monthly_limit_usd":       "20",
		"telegram_chat_id":        "",
		"outlook_client_id":       "",
		"gmail_address":           "",
	}
	if got := settings(); !maps.Equal(got, want) {
		t.Errorf("settings = %v, want %v", got, want)
	}

	want = map[string]string{
		"openai_base_url":         "https://workspace.example/compatible-mode/v1",
		"openai_model":            "qwen4-max",
		"custom_input_usd_per_m":  "",
		"custom_output_usd_per_m": "",
		"task_cap_usd":            "1.5",
		"monthly_limit_usd":       "30",
		"telegram_chat_id":        "123456789",
		"outlook_client_id":       "",
		"gmail_address":           "",
	}
	for key, value := range want {
		if status, body := request(t, a.client, "PUT", a.url+"/api/settings/"+key, `{"value":"`+value+`"}`); status != http.StatusNoContent {
			t.Fatalf("PUT %s = %d %s, want 204", key, status, body)
		}
	}
	if got := settings(); !maps.Equal(got, want) {
		t.Errorf("settings after PUT = %v, want %v", got, want)
	}

	tokenHash, err := a.db.Setting(context.Background(), "auth_token_sha256")
	if err != nil {
		t.Fatal(err)
	}
	if status, _ := request(t, a.client, "PUT", a.url+"/api/settings/provider", `{"value":"anthropic"}`); status != http.StatusNotFound {
		t.Errorf("PUT provider = %d, want 404", status)
	}
	if status, _ := request(t, a.client, "PUT", a.url+"/api/settings/auth_token_sha256", `{"value":"x"}`); status != http.StatusNotFound {
		t.Errorf("PUT auth_token_sha256 = %d, want 404", status)
	}
	if got, err := a.db.Setting(context.Background(), "auth_token_sha256"); err != nil || got != tokenHash {
		t.Errorf("auth_token_sha256 after a refused PUT = %q, %v, want it unchanged", got, err)
	}
}
