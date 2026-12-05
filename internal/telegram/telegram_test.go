package telegram_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html"
	"io"
	"math"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"testing/quick"
	"testing/synctest"
	"time"
	"unicode/utf16"

	"github.com/rickdaalhuizen/xot/internal/telegram"
	"github.com/rickdaalhuizen/xot/internal/testkit"
)

const (
	token        = "123456:ABC-DEF1234ghIkl-zyx57W2v1u123ew11"
	ownerChat    = 1111111
	strangerChat = 2222222
	abcSHA256    = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
)

type request struct {
	Method      string
	Path        string
	ContentType string
	Body        map[string]any
}

type recorder struct {
	mu   sync.Mutex
	seen []request
}

func (r *recorder) take() []request {
	r.mu.Lock()
	defer r.mu.Unlock()
	seen := r.seen
	r.seen = nil
	return seen
}

func fakeAPI(t *testing.T, answers map[string]string) (telegram.Bot, *recorder) {
	t.Helper()
	rec := &recorder{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("request body is not JSON: %v", err)
		}
		rec.mu.Lock()
		rec.seen = append(rec.seen, request{r.Method, r.URL.Path, r.Header.Get("Content-Type"), body})
		rec.mu.Unlock()
		answer, canned := answers[r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]]
		if !canned {
			answer = `{"ok":true,"result":true}`
		}
		io.WriteString(w, answer)
	}))
	t.Cleanup(server.Close)
	return telegram.Bot{BaseURL: server.URL, Token: token, ChatID: ownerChat}, rec
}

func sample(t *testing.T, name string, updateID int64) map[string]any {
	t.Helper()
	var update map[string]any
	if err := json.Unmarshal(testkit.Fixture(t, name), &update); err != nil {
		t.Fatal(err)
	}
	update["update_id"] = updateID
	return update
}

func messageIn(t *testing.T, chatID int64) map[string]any {
	t.Helper()
	message := sample(t, "telegram_message.json", 0)["message"].(map[string]any)
	message["chat"].(map[string]any)["id"] = chatID
	return message
}

func buttonPress(t *testing.T, updateID, chatID int64) map[string]any {
	t.Helper()
	update := sample(t, "telegram_callback_inline.json", updateID)
	query := update["callback_query"].(map[string]any)
	delete(query, "inline_message_id")
	query["message"] = messageIn(t, chatID)
	return update
}

func updates(t *testing.T, items ...map[string]any) map[string]string {
	t.Helper()
	if items == nil {
		items = []map[string]any{}
	}
	body, err := json.Marshal(map[string]any{"ok": true, "result": items})
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{"getUpdates": string(body)}
}

func units(text string) int {
	return len(utf16.Encode([]rune(text)))
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPollRequestFollowsThePublishedFormat(t *testing.T) {
	bot, api := fakeAPI(t, updates(t))

	if _, _, err := bot.Poll(context.Background(), 7); err != nil {
		t.Fatal(err)
	}

	seen := api.take()
	if len(seen) != 1 {
		t.Fatalf("requests = %d, want 1", len(seen))
	}
	got := seen[0]
	if got.Method != http.MethodPost || got.Path != "/bot"+token+"/getUpdates" || got.ContentType != "application/json" {
		t.Fatalf("request = %s %s (%s)", got.Method, got.Path, got.ContentType)
	}
	timeout, _ := got.Body["timeout"].(float64)
	if timeout <= 0 {
		t.Fatalf("timeout = %v, the documentation asks for a positive long-poll timeout", got.Body["timeout"])
	}
	delete(got.Body, "timeout")
	want := map[string]any{"offset": float64(7), "allowed_updates": []any{"message", "callback_query"}}
	if !reflect.DeepEqual(got.Body, want) {
		t.Fatalf("body without timeout = %v, want %v", got.Body, want)
	}
}

func TestPollReturnsTheOwnersTextMessage(t *testing.T) {
	bot, _ := fakeAPI(t, updates(t, sample(t, "telegram_message.json", 10000)))

	got, next, err := bot.Poll(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}

	want := []telegram.Update{{ID: 10000, Text: "/start"}}
	if !reflect.DeepEqual(got, want) || next != 10001 {
		t.Fatalf("updates = %+v next = %d, want %+v next = 10001", got, next, want)
	}
}

func TestPollReturnsTheOwnersButtonPress(t *testing.T) {
	bot, _ := fakeAPI(t, updates(t, buttonPress(t, 10000, ownerChat)))

	got, next, err := bot.Poll(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}

	want := telegram.Callback{ID: "4382bfdwdsb323b2d9", MessageID: 1365, Data: "Data from button callback"}
	if len(got) != 1 || got[0].ID != 10000 || got[0].Text != "" || got[0].Callback == nil || *got[0].Callback != want || next != 10001 {
		t.Fatalf("updates = %+v next = %d, want one press %+v and next = 10001", got, next, want)
	}
}

func TestPollDropsEverythingOutsideTheAllowedChat(t *testing.T) {
	strangersMessage := sample(t, "telegram_message.json", 10000)
	strangersMessage["message"] = messageIn(t, strangerChat)

	cases := map[string]map[string]any{
		"a message in another chat":           strangersMessage,
		"a button press in another chat":      buttonPress(t, 10000, strangerChat),
		"a button press without its message":  sample(t, "telegram_callback_inline.json", 10000),
		"a message without text from anybody": sample(t, "telegram_voice.json", 10000),
	}
	for name, update := range cases {
		t.Run(name, func(t *testing.T) {
			bot, _ := fakeAPI(t, updates(t, update))

			got, next, err := bot.Poll(context.Background(), 0)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 0 || next != 10001 {
				t.Fatalf("updates = %+v next = %d, want none and next = 10001", got, next)
			}
		})
	}
}

func TestPollConfirmsDroppedUpdatesToo(t *testing.T) {
	strangersMessage := sample(t, "telegram_message.json", 10001)
	strangersMessage["message"] = messageIn(t, strangerChat)
	bot, _ := fakeAPI(t, updates(t,
		sample(t, "telegram_message.json", 10000),
		strangersMessage,
		sample(t, "telegram_voice.json", 10002),
	))

	got, next, err := bot.Poll(context.Background(), 10000)
	if err != nil {
		t.Fatal(err)
	}

	if len(got) != 1 || got[0].ID != 10000 || next != 10003 {
		t.Fatalf("updates = %+v next = %d, want update 10000 only and next = 10003", got, next)
	}
}

func TestPollKeepsTheOffsetWhenNothingArrived(t *testing.T) {
	bot, _ := fakeAPI(t, updates(t))

	got, next, err := bot.Poll(context.Background(), 10003)
	if err != nil {
		t.Fatal(err)
	}

	if len(got) != 0 || next != 10003 {
		t.Fatalf("updates = %+v next = %d, want none and next = 10003", got, next)
	}
}

func TestAnAPIErrorCarriesItsCodeAndRetryDelay(t *testing.T) {
	url, _ := testkit.Provider(t, http.StatusTooManyRequests,
		[]byte(`{"ok":false,"error_code":429,"description":"Too Many Requests: retry after 5","parameters":{"retry_after":5}}`))
	bot := telegram.Bot{BaseURL: url, Token: token, ChatID: ownerChat}

	_, next, err := bot.Poll(context.Background(), 10003)

	var failure *telegram.Error
	if !errors.As(err, &failure) {
		t.Fatalf("err = %v, want a *telegram.Error", err)
	}
	want := telegram.Error{Code: 429, Description: "Too Many Requests: retry after 5", RetryAfter: 5 * time.Second}
	if *failure != want || next != 10003 {
		t.Fatalf("failure = %+v next = %d, want %+v and next = 10003", *failure, next, want)
	}
}

func TestAnAnswerThatIsNotJSONReportsTheStatus(t *testing.T) {
	url, _ := testkit.Provider(t, http.StatusBadGateway, []byte("<html>Bad Gateway</html>"))
	bot := telegram.Bot{BaseURL: url, Token: token, ChatID: ownerChat}

	err := bot.Send(context.Background(), "hello")

	if err == nil || !strings.Contains(err.Error(), "502") {
		t.Fatalf("err = %v, want one that names status 502", err)
	}
}

func TestSendPostsTheTextToTheAllowedChat(t *testing.T) {
	bot, api := fakeAPI(t, nil)

	if err := bot.Send(context.Background(), "hello"); err != nil {
		t.Fatal(err)
	}

	seen := api.take()
	if len(seen) != 1 {
		t.Fatalf("requests = %d, want 1", len(seen))
	}
	got := seen[0]
	if got.Method != http.MethodPost || got.Path != "/bot"+token+"/sendMessage" || got.ContentType != "application/json" {
		t.Fatalf("request = %s %s (%s)", got.Method, got.Path, got.ContentType)
	}
	want := map[string]any{"chat_id": float64(ownerChat), "text": "hello", "parse_mode": "HTML"}
	if !reflect.DeepEqual(got.Body, want) {
		t.Fatalf("body = %v, want %v", got.Body, want)
	}
}

func TestSendRendersMarkdownAsTelegramHTML(t *testing.T) {
	bot, api := fakeAPI(t, nil)

	if err := bot.Send(context.Background(), "**Foo** & `bar`"); err != nil {
		t.Fatal(err)
	}

	got, _ := api.take()[0].Body["text"].(string)
	if want := "<b>Foo</b> &amp; <code>bar</code>"; got != want {
		t.Fatalf("text = %q, want %q", got, want)
	}
}

func TestAskApprovalShowsTheTextLiterally(t *testing.T) {
	bot, api := fakeAPI(t, nil)

	if err := bot.AskApproval(context.Background(), "Run 3 wants to call <x> & **y**", `{"cmd":"rm **/*_old* <x> & `+"`y`"+`"}`, 7, abcSHA256); err != nil {
		t.Fatal(err)
	}

	got, _ := api.take()[0].Body["text"].(string)
	if want := "Run 3 wants to call &lt;x&gt; &amp; **y**\n<pre>{\"cmd\":\"rm **/*_old* &lt;x&gt; &amp; `y`\"}</pre>"; got != want {
		t.Fatalf("text = %q, want %q", got, want)
	}
}

func TestHTMLFollowsTheBotAPIFormatting(t *testing.T) {
	cases := []struct{ name, markdown, want string }{
		{"bold", "**bold**", "<b>bold</b>"},
		{"italic star", "*it*", "<i>it</i>"},
		{"italic underscore", "_it_", "<i>it</i>"},
		{"inline code is escaped and literal", "`a<b **c**`", "<code>a&lt;b **c**</code>"},
		{"bold holds code", "**`x`**", "<b><code>x</code></b>"},
		{"fence drops the language line", "```go\nif a < b {}\n```", "<pre>if a &lt; b {}</pre>"},
		{"unclosed fence runs to the end", "```\nx & y", "<pre>x &amp; y</pre>"},
		{"link", "[docs](https://example.com/?a=1&b=2)", `<a href="https://example.com/?a=1&amp;b=2">docs</a>`},
		{"link with another scheme stays text", "[x](javascript:alert(1))", "[x](javascript:alert(1))"},
		{"heading", "# Title\ntext", "<b>Title</b>\ntext"},
		{"bullets", "- one\n* two\n  - nested", "• one\n• two\n  • nested"},
		{"bold in a bullet", "- **foo** bar", "• <b>foo</b> bar"},
		{"bold with trailing colon", "- **foo:** bar", "• <b>foo:</b> bar"},
		{"bold after a number", "1. **foo**: bar", "1. <b>foo</b>: bar"},
		{"bold next to punctuation", "(**foo**), **bar**.", "(<b>foo</b>), <b>bar</b>."},
		{"bold with inner spaces", "** foo **", "<b> foo </b>"},
		{"snake case is not italic", "snake_case_name", "snake_case_name"},
		{"spaced stars are not italic", "2 * 3 * 4", "2 * 3 * 4"},
		{"unmatched markers stay", "**open", "**open"},
		{"special characters", "a < b > c & d", "a &lt; b &gt; c &amp; d"},
	}
	for _, c := range cases {
		if got := telegram.HTML(c.markdown); got != c.want {
			t.Errorf("%s: HTML(%q) = %q, want %q", c.name, c.markdown, got, c.want)
		}
	}
}

var (
	htmlToken   = regexp.MustCompile(`</?[a-z]+(?: [^<>]*)?>`)
	htmlEntity  = regexp.MustCompile(`&(?:lt|gt|amp|quot);`)
	allowedTags = map[string]bool{"b": true, "i": true, "code": true, "pre": true, "a": true}
)

func TestHTMLIsAlwaysAcceptedByTelegram(t *testing.T) {
	alphabet := []rune("ab \n\n*_`[]()#-<>&\"htp:/.")
	wellFormed := func(seed int64, size uint8) bool {
		random := rand.New(rand.NewSource(seed))
		var markdown strings.Builder
		for range int(size) + 1 {
			markdown.WriteRune(alphabet[random.Intn(len(alphabet))])
		}
		out := telegram.HTML(markdown.String())

		var open []string
		rest := out
		for {
			loc := htmlToken.FindStringIndex(rest)
			text := rest
			if loc != nil {
				text = rest[:loc[0]]
			}
			plain := htmlEntity.ReplaceAllString(text, "")
			if strings.ContainsAny(plain, "<>&") {
				t.Logf("%q: unescaped character in %q", markdown.String(), text)
				return false
			}
			if len(open) > 0 && (open[len(open)-1] == "code" || open[len(open)-1] == "pre") && loc != nil && !strings.HasPrefix(rest[loc[0]:], "</") {
				t.Logf("%q: a tag opens inside code in %q", markdown.String(), out)
				return false
			}
			if loc == nil {
				break
			}
			tag := rest[loc[0]:loc[1]]
			name := strings.TrimLeft(strings.Fields(strings.Trim(tag, "<>/"))[0], "/")
			if !allowedTags[name] {
				t.Logf("%q: tag %s is not in the Bot API list", markdown.String(), tag)
				return false
			}
			if strings.HasPrefix(tag, "</") {
				if len(open) == 0 || open[len(open)-1] != name {
					t.Logf("%q: %s closes a tag that is not the innermost in %q", markdown.String(), tag, out)
					return false
				}
				open = open[:len(open)-1]
			} else {
				open = append(open, name)
			}
			rest = rest[loc[1]:]
		}
		if len(open) != 0 {
			t.Logf("%q: unclosed %v in %q", markdown.String(), open, out)
			return false
		}
		return true
	}
	if err := quick.Check(wellFormed, &quick.Config{MaxCount: 5000}); err != nil {
		t.Fatal(err)
	}
}

func TestHTMLKeepsEveryLetterTheModelWrote(t *testing.T) {
	alphabet := []rune("ab \n*_[]#-<>&")
	keepsText := func(seed int64, size uint8) bool {
		random := rand.New(rand.NewSource(seed))
		var markdown strings.Builder
		for range int(size) + 1 {
			markdown.WriteRune(alphabet[random.Intn(len(alphabet))])
		}
		letters := func(s string) string {
			return strings.Join(regexp.MustCompile(`[ab]`).FindAllString(s, -1), "")
		}
		shown := html.UnescapeString(htmlToken.ReplaceAllString(telegram.HTML(markdown.String()), ""))
		if letters(shown) != letters(markdown.String()) {
			t.Logf("%q rendered as %q", markdown.String(), shown)
			return false
		}
		return true
	}
	if err := quick.Check(keepsText, &quick.Config{MaxCount: 5000}); err != nil {
		t.Fatal(err)
	}
}

func TestSendRefusesAnEmptyText(t *testing.T) {
	bot, api := fakeAPI(t, nil)

	err := bot.Send(context.Background(), "")

	if err == nil || len(api.take()) != 0 {
		t.Fatalf("err = %v, want an error and no request", err)
	}
}

func TestSendKeepsATextThatFitsInOneMessage(t *testing.T) {
	bot, api := fakeAPI(t, nil)

	if err := bot.Send(context.Background(), strings.Repeat("a", 4096)); err != nil {
		t.Fatal(err)
	}

	if seen := api.take(); len(seen) != 1 {
		t.Fatalf("messages = %d, want 1 for 4096 characters", len(seen))
	}
}

func TestSendSplitsALongTextIntoMessagesTelegramAccepts(t *testing.T) {
	bot, api := fakeAPI(t, nil)
	alphabet := []rune{'a', 'é', '€', '😀', '\n'}

	arrivesWhole := func(seed int64, size uint16) bool {
		random := rand.New(rand.NewSource(seed))
		var text strings.Builder
		for range int(size)%12000 + 1 {
			text.WriteRune(alphabet[random.Intn(len(alphabet))])
		}
		if err := bot.Send(context.Background(), text.String()); err != nil {
			t.Log(err)
			return false
		}
		var arrived strings.Builder
		for _, message := range api.take() {
			part, _ := message.Body["text"].(string)
			if n := units(part); n < 1 || n > 4096 {
				t.Logf("a message of %d UTF-16 units", n)
				return false
			}
			arrived.WriteString(part)
		}
		return arrived.String() == text.String()
	}
	if err := quick.Check(arrivesWhole, nil); err != nil {
		t.Fatal(err)
	}
}

func TestAskApprovalPutsBothButtonsUnderTheLastMessage(t *testing.T) {
	bot, api := fakeAPI(t, nil)

	if err := bot.AskApproval(context.Background(), strings.Repeat("a", 5000), "", 42, abcSHA256); err != nil {
		t.Fatal(err)
	}

	seen := api.take()
	if len(seen) != 2 {
		t.Fatalf("messages = %d, want 2 for 5000 characters", len(seen))
	}
	if _, early := seen[0].Body["reply_markup"]; early {
		t.Fatalf("the first message carries buttons: %v", seen[0].Body)
	}
	markup, _ := seen[1].Body["reply_markup"].(map[string]any)
	rows, _ := markup["inline_keyboard"].([]any)
	if len(rows) != 1 {
		t.Fatalf("reply_markup = %v, want one row of buttons", seen[1].Body["reply_markup"])
	}
	row, _ := rows[0].([]any)
	if len(row) != 2 {
		t.Fatalf("row = %v, want 2 buttons", rows[0])
	}
	wants := []struct {
		label    string
		decision telegram.Decision
	}{
		{"Allow once", telegram.Decision{Allow: true, ApprovalID: 42, HashPrefix: "ba7816bf8f01cfea"}},
		{"Deny", telegram.Decision{Allow: false, ApprovalID: 42, HashPrefix: "ba7816bf8f01cfea"}},
	}
	for i, want := range wants {
		button, _ := row[i].(map[string]any)
		data, _ := button["callback_data"].(string)
		decision, err := telegram.ParseDecision(data)
		if err != nil {
			t.Fatalf("button %d data %q: %v", i, data, err)
		}
		if button["text"] != want.label || decision != want.decision || len(button) != 2 {
			t.Fatalf("button %d = %v (%+v), want %q with %+v", i, button, decision, want.label, want.decision)
		}
	}
}

func TestAskApprovalRefusesAHashItCannotPutOnAButton(t *testing.T) {
	for _, hash := range []string{"", "ba7816bf", strings.ToUpper(abcSHA256), "not a hash at all, but long enough"} {
		bot, api := fakeAPI(t, nil)

		err := bot.AskApproval(context.Background(), "Send the mail?", "", 42, hash)

		if err == nil || len(api.take()) != 0 {
			t.Fatalf("hash %q: err = %v, want an error and no request", hash, err)
		}
	}
}

func TestAnswerAcknowledgesThePressAndRemovesTheButtons(t *testing.T) {
	bot, api := fakeAPI(t, nil)

	err := bot.Answer(context.Background(), telegram.Callback{ID: "4382bfdwdsb323b2d9", MessageID: 1365}, "Allowed once.")
	if err != nil {
		t.Fatal(err)
	}

	seen := api.take()
	if len(seen) != 2 {
		t.Fatalf("requests = %d, want 2", len(seen))
	}
	wants := []struct {
		path string
		body map[string]any
	}{
		{"/bot" + token + "/answerCallbackQuery", map[string]any{"callback_query_id": "4382bfdwdsb323b2d9", "text": "Allowed once."}},
		{"/bot" + token + "/editMessageReplyMarkup", map[string]any{
			"chat_id":      float64(ownerChat),
			"message_id":   float64(1365),
			"reply_markup": map[string]any{"inline_keyboard": []any{}},
		}},
	}
	for i, want := range wants {
		if seen[i].Path != want.path || !reflect.DeepEqual(seen[i].Body, want.body) {
			t.Fatalf("request %d = %s %v, want %s %v", i, seen[i].Path, seen[i].Body, want.path, want.body)
		}
	}
}

func TestAnswerCutsTheNoteToTheAlertLimit(t *testing.T) {
	bot, api := fakeAPI(t, nil)
	note := strings.Repeat("😀", 150)

	if err := bot.Answer(context.Background(), telegram.Callback{ID: "1", MessageID: 1}, note); err != nil {
		t.Fatal(err)
	}

	sent, _ := api.take()[0].Body["text"].(string)
	if n := units(sent); n < 1 || n > 200 || !strings.HasPrefix(note, sent) {
		t.Fatalf("note of %d UTF-16 units %q, want a prefix of 1 to 200", n, sent)
	}
}

func TestAnswerRemovesTheButtonsEvenWhenThePressIsTooOld(t *testing.T) {
	bot, api := fakeAPI(t, map[string]string{
		"answerCallbackQuery": `{"ok":false,"error_code":400,"description":"Bad Request: query is too old and response timeout expired or query ID is invalid"}`,
	})

	err := bot.Answer(context.Background(), telegram.Callback{ID: "1", MessageID: 1365}, "Allowed once.")

	var failure *telegram.Error
	if !errors.As(err, &failure) || failure.Code != 400 {
		t.Fatalf("err = %v, want the 400 from answerCallbackQuery", err)
	}
	seen := api.take()
	if len(seen) != 2 || seen[1].Path != "/bot"+token+"/editMessageReplyMarkup" {
		t.Fatalf("requests = %+v, want the buttons removed after the failed acknowledgement", seen)
	}
}

func TestADecisionSurvivesTheButton(t *testing.T) {
	survives := func(allow bool, id int64, hash [8]byte) bool {
		id &= math.MaxInt64
		if id == 0 {
			id = 1
		}
		decision := telegram.Decision{Allow: allow, ApprovalID: id, HashPrefix: hex.EncodeToString(hash[:])}
		data := decision.String()
		parsed, err := telegram.ParseDecision(data)
		return err == nil && parsed == decision && len(data) >= 1 && len(data) <= 64
	}
	if err := quick.Check(survives, nil); err != nil {
		t.Fatal(err)
	}
}

func TestParseDecisionRejectsWhatAskApprovalNeverSends(t *testing.T) {
	valid := telegram.Decision{Allow: true, ApprovalID: 42, HashPrefix: "ba7816bf8f01cfea"}.String()
	allow, rest, _ := strings.Cut(valid, "42")
	cases := []string{
		"",
		"Data from button callback",
		allow + "042" + rest,
		allow + "+42" + rest,
		allow + "-42" + rest,
		allow + "0" + rest,
		allow + "9223372036854775808" + rest,
		allow + " 42" + rest,
		strings.ToUpper(valid),
		strings.Replace(valid, "ba7816bf8f01cfea", "BA7816BF8F01CFEA", 1),
		strings.Replace(valid, "ba7816bf8f01cfea", "ba7816bf8f01cfe", 1),
		strings.Replace(valid, "ba7816bf8f01cfea", "ba7816bf8f01cfea4", 1),
		strings.Replace(valid, "ba7816bf8f01cfea", "ba7816bf8f01cfeg", 1),
		"x" + valid,
		valid + "\n",
		valid + valid,
	}
	for _, data := range cases {
		if decision, err := telegram.ParseDecision(data); err == nil {
			t.Errorf("ParseDecision(%q) = %+v, want an error", data, decision)
		}
	}
}

func TestNoErrorNamesTheBotToken(t *testing.T) {
	bots := map[string]telegram.Bot{
		"a closed port":     {BaseURL: "http://127.0.0.1:1", Token: token, ChatID: ownerChat},
		"a broken base URL": {BaseURL: "http://[::1", Token: token, ChatID: ownerChat},
		"a dead transport": {BaseURL: "https://telegram.invalid", Token: token, ChatID: ownerChat,
			Transport: roundTrip(func(*http.Request) (*http.Response, error) { return nil, errors.New("link down") })},
	}
	for name, bot := range bots {
		t.Run(name, func(t *testing.T) {
			_, _, pollErr := bot.Poll(context.Background(), 0)
			failures := map[string]error{
				"Poll":        pollErr,
				"Send":        bot.Send(context.Background(), "hello"),
				"AskApproval": bot.AskApproval(context.Background(), "Send the mail?", "", 42, abcSHA256),
				"Answer":      bot.Answer(context.Background(), telegram.Callback{ID: "1", MessageID: 1}, "Allowed once."),
			}
			for call, err := range failures {
				if err == nil {
					t.Fatalf("%s succeeded", call)
				}
				if strings.Contains(err.Error(), token) || strings.Contains(strings.ReplaceAll(err.Error(), "%3A", ":"), token) {
					t.Fatalf("%s error names the token: %v", call, err)
				}
			}
		})
	}
}

func TestTheBotTokenDoesNotFollowARedirect(t *testing.T) {
	elsewhere, requests := testkit.Provider(t, http.StatusOK, []byte(`{"ok":true,"result":true}`))
	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirecting.Close)
	bot := telegram.Bot{BaseURL: redirecting.URL, Token: token, ChatID: ownerChat}

	err := bot.Send(context.Background(), "hello")

	if err == nil || len(requests()) != 0 {
		t.Fatalf("err = %v, requests to the redirect target = %d, want an error and 0", err, len(requests()))
	}
}

func TestPollGivesUpOnADeadConnectionAfterTheLongPollCouldHaveAnswered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var askedSeconds float64
		bot := telegram.Bot{BaseURL: "https://telegram.invalid", Token: token, ChatID: ownerChat,
			Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					return nil, err
				}
				askedSeconds, _ = body["timeout"].(float64)
				<-r.Context().Done()
				return nil, r.Context().Err()
			})}
		start := time.Now()

		_, _, err := bot.Poll(context.Background(), 0)

		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want a deadline", err)
		}
		if waited := time.Since(start); askedSeconds <= 0 || waited <= time.Duration(askedSeconds)*time.Second {
			t.Fatalf("gave up after %v on a long poll of %v s", waited, askedSeconds)
		}
	})
}

func TestLoadRefusesABadChatIDWithoutEchoingIt(t *testing.T) {
	db, v := testkit.Open(t)
	for _, bad := range []string{"0", "hunter2-not-a-number"} {
		testkit.Set(t, db, telegram.ChatSetting, bad)
		_, ok, err := telegram.Load(context.Background(), db, v, "http://127.0.0.1:1")
		if ok || err == nil {
			t.Fatalf("Load(%q) = ok %v, err %v, want an error", bad, ok, err)
		}
		if strings.Contains(err.Error(), bad) {
			t.Errorf("error %q repeats the setting value %q", err, bad)
		}
	}
}
