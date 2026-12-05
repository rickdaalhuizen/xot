package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rickdaalhuizen/xot/internal/run"
	"github.com/rickdaalhuizen/xot/internal/store"
	"github.com/rickdaalhuizen/xot/internal/telegram"
	"github.com/rickdaalhuizen/xot/internal/testkit"
)

const (
	ownerChat    = 1111111
	strangerChat = 2222222
	abcSHA256    = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
)

type fakeTelegram struct {
	mu      sync.Mutex
	updates string
	sent    []map[string]any
	methods []string
}

func (f *fakeTelegram) bot(t *testing.T) telegram.Bot {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		raw, _ := io.ReadAll(r.Body)
		json.Unmarshal(raw, &body)
		method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		f.mu.Lock()
		defer f.mu.Unlock()
		f.methods = append(f.methods, method)
		if method == "sendMessage" {
			f.sent = append(f.sent, body)
		}
		if method == "getUpdates" {
			io.WriteString(w, `{"ok":true,"result":`+f.updates+`}`)
			f.updates = "[]"
			return
		}
		io.WriteString(w, `{"ok":true,"result":true}`)
	}))
	t.Cleanup(server.Close)
	return telegram.Bot{BaseURL: server.URL, Token: "123456:ABC", ChatID: ownerChat}
}

func newBridge(t *testing.T) (*Bridge, *store.DB) {
	t.Helper()
	db, v := testkit.Open(t)
	engine := run.New(db, v)
	return &Bridge{DB: db, Engine: engine, Vault: v,
		submitted: map[int64]bool{}, asked: map[int64]bool{}, reported: map[int64]bool{}}, db
}

func seedApproval(t *testing.T, db *store.DB) int64 {
	t.Helper()
	ctx := context.Background()
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Write.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	mustExec(`INSERT INTO tasks (goal, status, cap_usd_micros, created_at_unix_ms) VALUES ('g', 'open', 1000000, 1)`)
	mustExec(`INSERT INTO runs (task_id, state, created_at_unix_ms) VALUES (1, 'awaiting_approval', 1)`)
	mustExec(`INSERT INTO approvals (run_id, tool_name, args_json, args_sha256, status, expires_at_unix_ms, created_at_unix_ms)
		VALUES (1, 'telegram_send', '{"text":"hi"}', ?, 'pending', ?, 1)`, abcSHA256, time.Now().Add(time.Hour).UnixMilli())
	return 1
}

func status(t *testing.T, db *store.DB, id int64) string {
	t.Helper()
	var s string
	if err := db.Read.QueryRow(`SELECT status FROM approvals WHERE id = ?`, id).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func press(b *Bridge, bot telegram.Bot, fake *fakeTelegram, data string) {
	fake.mu.Lock()
	fake.updates = fmt.Sprintf(`[{"update_id":5,"callback_query":{"id":"c1","data":%q,"message":{"message_id":9,"chat":{"id":%d}}}}]`, data, ownerChat)
	fake.mu.Unlock()
	if err := b.pollOnce(context.Background(), bot); err != nil {
		panic(err)
	}
}

func TestOnlyAButtonWithTheMatchingHashDecides(t *testing.T) {
	b, db := newBridge(t)
	id := seedApproval(t, db)
	fake := &fakeTelegram{}
	bot := fake.bot(t)

	press(b, bot, fake, telegram.Decision{Allow: true, ApprovalID: id, HashPrefix: strings.Repeat("0", 16)}.String())
	if got := status(t, db, id); got != "pending" {
		t.Fatalf("a button with another hash left the approval %q, want pending", got)
	}

	press(b, bot, fake, telegram.Decision{Allow: true, ApprovalID: id, HashPrefix: abcSHA256[:16]}.String())
	if got := status(t, db, id); got != "approved" {
		t.Fatalf("the matching button left the approval %q, want approved", got)
	}

	press(b, bot, fake, telegram.Decision{Allow: false, ApprovalID: id, HashPrefix: abcSHA256[:16]}.String())
	if got := status(t, db, id); got != "approved" {
		t.Fatalf("a second press changed the decision to %q", got)
	}
}

func TestAMessageFromAnotherChatStartsNoRun(t *testing.T) {
	b, db := newBridge(t)
	fake := &fakeTelegram{updates: fmt.Sprintf(`[{"update_id":1,"message":{"message_id":1,"chat":{"id":%d},"text":"hello"}}]`, strangerChat)}
	bot := fake.bot(t)

	if err := b.pollOnce(context.Background(), bot); err != nil {
		t.Fatal(err)
	}

	var n int
	db.Read.QueryRow(`SELECT COUNT(*) FROM runs`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d runs after a stranger's message, want 0", n)
	}
}

func TestTheOwnersMessageStartsOneRunAndTheOffsetSurvives(t *testing.T) {
	b, db := newBridge(t)
	fake := &fakeTelegram{updates: fmt.Sprintf(`[{"update_id":41,"message":{"message_id":1,"chat":{"id":%d},"text":"what time is it"}}]`, ownerChat)}
	bot := fake.bot(t)

	if err := b.pollOnce(context.Background(), bot); err != nil {
		t.Fatal(err)
	}

	var n int
	db.Read.QueryRow(`SELECT COUNT(*) FROM runs`).Scan(&n)
	if n != 1 {
		t.Fatalf("%d runs, want 1", n)
	}
	got, err := b.offset(context.Background(), ownerChat)
	if err != nil || got != 42 {
		t.Fatalf("offset = %d, %v, want 42", got, err)
	}
	if other, _ := b.offset(context.Background(), strangerChat); other != 0 {
		t.Fatalf("offset for another chat = %d, want 0", other)
	}
}

func TestAPendingApprovalIsAskedOnceWithButtonsThatFitTheLimit(t *testing.T) {
	b, db := newBridge(t)
	seedApproval(t, db)
	fake := &fakeTelegram{}
	bot := fake.bot(t)

	b.askPending(context.Background(), bot)
	b.askPending(context.Background(), bot)

	if len(fake.sent) != 1 {
		t.Fatalf("%d prompts, want 1", len(fake.sent))
	}
	rows := fake.sent[0]["reply_markup"].(map[string]any)["inline_keyboard"].([]any)[0].([]any)
	for _, cell := range rows {
		// Bot API, InlineKeyboardButton: callback_data is 1-64 bytes.
		if data := cell.(map[string]any)["callback_data"].(string); len(data) > 64 {
			t.Errorf("callback_data %q is %d bytes, limit 64", data, len(data))
		}
	}
}

func TestAScheduledRunIsReportedOnce(t *testing.T) {
	b, db := newBridge(t)
	ctx := context.Background()
	for _, q := range []string{
		`INSERT INTO schedules (goal, cap_usd_micros, cron, time_zone, next_run_at_unix_ms, missed_run_policy, catch_up_window_ms, enabled)
			VALUES ('g', 1, '* * * * *', 'UTC', 1, 'skip', 0, 1)`,
		`INSERT INTO tasks (schedule_id, goal, status, cap_usd_micros, created_at_unix_ms) VALUES (1, 'g', 'open', 1, 1)`,
		`INSERT INTO messages (task_id, role, body, created_at_unix_ms) VALUES (1, 'assistant', 'all quiet', 1)`,
		`INSERT INTO runs (task_id, state, created_at_unix_ms) VALUES (1, 'succeeded', 1)`,
	} {
		if _, err := db.Write.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	fake := &fakeTelegram{}
	bot := fake.bot(t)

	b.reportFinished(ctx, bot, 0)
	b.reportFinished(ctx, bot, 0)

	if len(fake.sent) != 1 || fake.sent[0]["text"] != "Schedule 1: all quiet" {
		t.Fatalf("sent = %v, want one message %q", fake.sent, "Schedule 1: all quiet")
	}
}
