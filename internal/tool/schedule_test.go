package tool_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rickdaalhuizen/xot/internal/store"
	"github.com/rickdaalhuizen/xot/internal/telegram"
	"github.com/rickdaalhuizen/xot/internal/testkit"
	"github.com/rickdaalhuizen/xot/internal/tool"
)

func countSchedules(t *testing.T, db *store.DB, where string) int {
	t.Helper()
	var n int
	if err := db.Read.QueryRow(`SELECT COUNT(*) FROM schedules WHERE ` + where).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestScheduleCreateStoresAFutureRunWithTheTaskCap(t *testing.T) {
	db, _ := testkit.Open(t)
	testkit.Set(t, db, "task_cap_usd", "0.5")

	call(t, tool.ScheduleCreate(db), `{"goal":"check the weather","cron":"0 8 * * *","time_zone":"Europe/Brussels"}`)

	var nextMs, capMicros int64
	var policy string
	if err := db.Read.QueryRow(`SELECT next_run_at_unix_ms, cap_usd_micros, missed_run_policy FROM schedules`).Scan(&nextMs, &capMicros, &policy); err != nil {
		t.Fatal(err)
	}
	if nextMs <= time.Now().UnixMilli() {
		t.Errorf("first run %v is not in the future", time.UnixMilli(nextMs))
	}
	if capMicros != 500_000 {
		t.Errorf("cap = %d micro-USD, want 500000", capMicros)
	}
	if policy != "catch_up_once" {
		t.Errorf("policy = %q, want catch_up_once", policy)
	}
}

func TestScheduleCreateRefusesWhatCannotRun(t *testing.T) {
	for name, args := range map[string]string{
		"empty goal":    `{"goal":" ","cron":"0 8 * * *","time_zone":"UTC"}`,
		"bad cron":      `{"goal":"g","cron":"every day","time_zone":"UTC"}`,
		"unknown zone":  `{"goal":"g","cron":"0 8 * * *","time_zone":"Mars/Base"}`,
		"local zone":    `{"goal":"g","cron":"0 8 * * *","time_zone":"Local"}`,
		"empty zone":    `{"goal":"g","cron":"0 8 * * *","time_zone":""}`,
		"never matches": `{"goal":"g","cron":"0 0 31 2 *","time_zone":"UTC"}`,
		"too frequent":  `{"goal":"g","cron":"*/5 * * * *","time_zone":"UTC"}`,
		"uneven bursts": `{"goal":"g","cron":"0,10 8 * * *","time_zone":"UTC"}`,
	} {
		t.Run(name, func(t *testing.T) {
			db, _ := testkit.Open(t)
			out := call(t, tool.ScheduleCreate(db), args)
			if strings.Contains(out, "created") {
				t.Errorf("result %q reports a schedule", out)
			}
			if n := countSchedules(t, db, "1=1"); n != 0 {
				t.Errorf("%d schedules stored, want 0", n)
			}
		})
	}
}

func TestScheduleCancelStopsOnlyTheNamedActiveSchedule(t *testing.T) {
	db, _ := testkit.Open(t)
	create := tool.ScheduleCreate(db)
	call(t, create, `{"goal":"a","cron":"0 8 * * *","time_zone":"UTC"}`)
	call(t, create, `{"goal":"b","cron":"0 9 * * *","time_zone":"UTC"}`)

	call(t, tool.ScheduleCancel(db), `{"id":1}`)
	out := call(t, tool.ScheduleCancel(db), `{"id":1}`)
	call(t, tool.ScheduleCancel(db), `{"id":99}`)

	if n := countSchedules(t, db, "enabled = 1"); n != 1 {
		t.Errorf("%d active schedules, want 1", n)
	}
	if strings.Contains(out, "cancelled") {
		t.Errorf("second cancel of the same id reported %q", out)
	}
	list := call(t, tool.ScheduleList(db), `{}`)
	if strings.Contains(list, `"a"`) || !strings.Contains(list, `"b"`) {
		t.Errorf("list = %q, want only schedule b", list)
	}
}

type listedSchedule struct {
	ID       int64  `json:"id"`
	Goal     string `json:"goal"`
	Cron     string `json:"cron"`
	TimeZone string `json:"time_zone"`
	NextRun  string `json:"next_run"`
	Skipped  int64  `json:"skipped"`
	Paused   bool   `json:"paused"`
}

func TestScheduleListIsAJSONArrayOfTheActiveSchedules(t *testing.T) {
	db, _ := testkit.Open(t)
	var empty []listedSchedule
	if out := call(t, tool.ScheduleList(db), `{}`); json.Unmarshal([]byte(out), &empty) != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty list = %q, want []", out)
	}

	call(t, tool.ScheduleCreate(db), `{"goal":"digest","cron":"0 8 * * 1-5","time_zone":"Europe/Brussels"}`)
	call(t, tool.ScheduleCreate(db), `{"goal":"gone","cron":"0 9 * * *","time_zone":"UTC"}`)
	call(t, tool.ScheduleCancel(db), `{"id":2}`)

	var got []listedSchedule
	if err := json.Unmarshal([]byte(call(t, tool.ScheduleList(db), `{}`)), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("%d schedules listed, want 1", len(got))
	}
	s := got[0]
	if s.ID != 1 || s.Goal != "digest" || s.Cron != "0 8 * * 1-5" || s.TimeZone != "Europe/Brussels" || s.Skipped != 0 || s.Paused {
		t.Errorf("listed %+v", s)
	}
	if _, err := time.Parse(time.RFC3339, s.NextRun); err != nil {
		t.Errorf("next_run %q is not RFC 3339: %v", s.NextRun, err)
	}
}

func TestTelegramSendReachesOnlyTheConfiguredChat(t *testing.T) {
	db, v := testkit.Open(t)
	var path, body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		path, body = r.URL.Path, string(raw)
		io.WriteString(w, `{"ok":true,"result":{}}`)
	}))
	t.Cleanup(server.Close)
	send := tool.TelegramSend(db, v, server.URL)

	if out := call(t, send, `{"text":"hi"}`); out == "sent" || path != "" {
		t.Fatalf("unconfigured send returned %q and called %q", out, path)
	}

	nonce, ciphertext := v.Seal([]byte("123456:ABC"))
	if _, err := db.Write.ExecContext(context.Background(), `INSERT INTO credentials (name, allowed_host, ciphertext, nonce, created_at_unix_ms)
		VALUES (?, ?, ?, ?, 1)`, telegram.CredentialName, telegram.CredentialHost, ciphertext, nonce); err != nil {
		t.Fatal(err)
	}
	testkit.Set(t, db, telegram.ChatSetting, "4242")

	if out := call(t, send, `{"text":"hi"}`); out != "sent" {
		t.Fatalf("result = %q, want sent", out)
	}
	if !strings.HasSuffix(path, "/sendMessage") || !strings.Contains(body, `"chat_id":4242`) {
		t.Errorf("request %s %s does not go to chat 4242", path, body)
	}
}

func TestScheduleCreateAcceptsTheFifteenMinuteMinimum(t *testing.T) {
	db, _ := testkit.Open(t)
	out := call(t, tool.ScheduleCreate(db), `{"goal":"g","cron":"*/15 * * * *","time_zone":"UTC"}`)
	if !strings.Contains(out, "created") {
		t.Errorf("result %q, want a created schedule", out)
	}
}

func TestScheduleCreateStoresAWatchURLAndRefusesOneThatIsNotHTTP(t *testing.T) {
	db, _ := testkit.Open(t)
	out := call(t, tool.ScheduleCreate(db), `{"goal":"tell me when the price changes","cron":"0 * * * *","time_zone":"UTC","watch_url":"https://example.com/price"}`)
	if !strings.Contains(out, "created") {
		t.Fatalf("result %q, want a created schedule", out)
	}
	var url string
	if err := db.Read.QueryRow(`SELECT watch_url FROM schedules`).Scan(&url); err != nil || url != "https://example.com/price" {
		t.Errorf("watch_url = %q, %v, want the given URL", url, err)
	}
	for _, bad := range []string{"ftp://example.com/x", "example.com/price", "file:///etc/passwd"} {
		out := call(t, tool.ScheduleCreate(db), `{"goal":"g","cron":"0 * * * *","time_zone":"UTC","watch_url":"`+bad+`"}`)
		if !strings.Contains(out, "refused") {
			t.Errorf("watch_url %q result %q, want a refusal", bad, out)
		}
	}
}
