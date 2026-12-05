package run_test

import (
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/rickdaalhuizen/xot/internal/testkit"
)

const basicReply = "我是来自阿里云的大规模语言模型，我叫千问。"

type sentMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// The system prompt is the first message; the turns of the thread follow it.
func conversation(t *testing.T, body []byte) []sentMessage {
	t.Helper()
	var request struct {
		Messages []sentMessage `json:"messages"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatalf("decode the request body: %v\n%s", err, body)
	}
	if len(request.Messages) == 0 || request.Messages[0].Role != "system" {
		t.Fatalf("the request does not start with the system prompt: %s", body)
	}
	return request.Messages[1:]
}

func TestTheRequestCarriesEarlierTurnsOfTheThread(t *testing.T) {
	db, v := testkit.Open(t)
	saveKey(t, db, v, "openai", testServerHost)
	providerURL, requestBodies := testkit.ScriptedProvider(t, testkit.Fixture(t, "openai_basic.sse"))
	testkit.Set(t, db, "openai_base_url", providerURL)
	engine := testkit.StartEngine(t, db, v)

	waitTerminal(t, engine, submit(t, engine, "first"))
	waitTerminal(t, engine, submit(t, engine, "second"))

	bodies := requestBodies()
	if len(bodies) != 2 {
		t.Fatalf("the provider got %d requests, want 2", len(bodies))
	}
	want := []sentMessage{{"user", "first"}, {"assistant", basicReply}, {"user", "second"}}
	if got := conversation(t, bodies[1]); !slices.Equal(got, want) {
		t.Errorf("second request carries %+v, want %+v", got, want)
	}
}

func TestTheThreadIsOrderedByTaskAndSkipsEmptyReplies(t *testing.T) {
	db, v := testkit.Open(t)
	saveKey(t, db, v, "openai", testServerHost)
	for _, statement := range []string{
		`INSERT INTO tasks (id, goal, status, cap_usd_micros, created_at_unix_ms) VALUES
			(1, 'one', 'done', 2000000, 1), (2, 'two', 'done', 2000000, 1), (3, 'three', 'open', 2000000, 1)`,
		`INSERT INTO messages (id, task_id, role, body, created_at_unix_ms) VALUES
			(1, 1, 'user', 'one', 1),
			(2, 2, 'user', 'two', 1),
			(3, 1, 'assistant', 'reply to one', 1),
			(4, 2, 'assistant', '', 1),
			(5, 3, 'user', 'three', 1)`,
		`INSERT INTO runs (id, task_id, state, created_at_unix_ms) VALUES (1, 3, 'queued', 1)`,
	} {
		if _, err := db.Write.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	providerURL, requestBodies := testkit.ScriptedProvider(t, testkit.Fixture(t, "openai_basic.sse"))
	testkit.Set(t, db, "openai_base_url", providerURL)
	engine := testkit.StartEngine(t, db, v)

	waitTerminal(t, engine, 1)

	want := []sentMessage{{"user", "one"}, {"assistant", "reply to one"}, {"user", "two\n\nthree"}}
	if got := conversation(t, requestBodies()[0]); !slices.Equal(got, want) {
		t.Errorf("request carries %+v, want %+v", got, want)
	}
}

func TestTheRequestCarriesAtMostFortyTurnsAndStartsWithTheOwner(t *testing.T) {
	db, v := testkit.Open(t)
	saveKey(t, db, v, "openai", testServerHost)
	tx, err := db.Write.Begin()
	if err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	var thread []sentMessage
	for task := 1; task <= 30; task++ {
		goal, reply := fmt.Sprintf("question %d", task), fmt.Sprintf("answer %d", task)
		exec(`INSERT INTO tasks (id, goal, status, cap_usd_micros, created_at_unix_ms) VALUES (?, ?, 'done', 2000000, 1)`, task, goal)
		exec(`INSERT INTO messages (task_id, role, body, created_at_unix_ms) VALUES (?, 'user', ?, 1), (?, 'assistant', ?, 1)`,
			task, goal, task, reply)
		thread = append(thread, sentMessage{"user", goal}, sentMessage{"assistant", reply})
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	providerURL, requestBodies := testkit.ScriptedProvider(t, testkit.Fixture(t, "openai_basic.sse"))
	testkit.Set(t, db, "openai_base_url", providerURL)
	engine := testkit.StartEngine(t, db, v)

	waitTerminal(t, engine, submit(t, engine, "latest"))
	thread = append(thread, sentMessage{"user", "latest"})

	sent := conversation(t, requestBodies()[0])
	// 40 turns back from the newest lands on a reply, which is dropped so the owner speaks first.
	if len(sent) != 39 || sent[0].Role != "user" {
		t.Fatalf("request carries %d turns starting with %q, want 39 starting with \"user\"", len(sent), sent[0].Role)
	}
	if want := thread[len(thread)-len(sent):]; !slices.Equal(sent, want) {
		t.Errorf("request carries %+v, want the newest turns %+v", sent, want)
	}
}
