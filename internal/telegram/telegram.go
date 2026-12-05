package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
)

const (
	longPollSeconds = 50
	callTimeout     = (longPollSeconds + 10) * time.Second
	// Bot API, sendMessage: text is 1-4096 characters.
	messageUnits = 4096
	// Bot API, answerCallbackQuery: text is 0-200 characters.
	noteUnits     = 200
	hashPrefixLen = 16
)

type Bot struct {
	BaseURL   string
	Token     string
	ChatID    int64
	Transport http.RoundTripper
}

type Update struct {
	ID       int64
	Text     string
	Callback *Callback
}

type Callback struct {
	ID        string
	MessageID int64
	Data      string
}

type Decision struct {
	Allow      bool
	ApprovalID int64
	HashPrefix string
}

type Error struct {
	Code        int
	Description string
	RetryAfter  time.Duration
}

func (e *Error) Error() string {
	return strconv.Itoa(e.Code) + " " + e.Description
}

type keyboard struct {
	Rows [][]button `json:"inline_keyboard"`
}

type button struct {
	Text string `json:"text"`
	Data string `json:"callback_data"`
}

func (b Bot) Poll(ctx context.Context, offset int64) ([]Update, int64, error) {
	type message struct {
		MessageID int64 `json:"message_id"`
		Chat      struct {
			ID int64 `json:"id"`
		} `json:"chat"`
		Text string `json:"text"`
	}
	var batch []struct {
		UpdateID      int64    `json:"update_id"`
		Message       *message `json:"message"`
		CallbackQuery *struct {
			ID      string   `json:"id"`
			Message *message `json:"message"`
			Data    string   `json:"data"`
		} `json:"callback_query"`
	}
	err := b.call(ctx, "getUpdates", map[string]any{
		"offset":          offset,
		"timeout":         longPollSeconds,
		"allowed_updates": []string{"message", "callback_query"},
	}, &batch)
	if err != nil {
		return nil, offset, err
	}

	var updates []Update
	next := offset
	for _, u := range batch {
		next = max(next, u.UpdateID+1)
		press := u.CallbackQuery
		switch {
		case u.Message != nil && u.Message.Chat.ID == b.ChatID && u.Message.Text != "":
			updates = append(updates, Update{ID: u.UpdateID, Text: u.Message.Text})
		case press != nil && press.Message != nil && press.Message.Chat.ID == b.ChatID:
			updates = append(updates, Update{ID: u.UpdateID, Callback: &Callback{press.ID, press.Message.MessageID, press.Data}})
		}
	}
	return updates, next, nil
}

func (b Bot) Send(ctx context.Context, text string) error {
	return b.send(ctx, text, HTML, "", nil)
}

// text and args are shown literally, args in a monospace block after the text.
func (b Bot) AskApproval(ctx context.Context, text, args string, approvalID int64, argsSHA256 string) error {
	if len(argsSHA256) < hashPrefixLen {
		return errors.New("telegram: the arguments hash is shorter than its button prefix")
	}
	allow := Decision{true, approvalID, argsSHA256[:hashPrefixLen]}.String()
	deny := Decision{false, approvalID, argsSHA256[:hashPrefixLen]}.String()
	if _, err := ParseDecision(allow); err != nil {
		return err
	}
	block := ""
	if args != "" {
		block = "\n<pre>" + escape(args) + "</pre>"
	}
	return b.send(ctx, text, escape, block, &keyboard{[][]button{{{"Allow once", allow}, {"Deny", deny}}}})
}

func (b Bot) Answer(ctx context.Context, press Callback, note string) error {
	if note != "" {
		note = split(note, noteUnits)[0]
	}
	acknowledged := b.call(ctx, "answerCallbackQuery", map[string]any{"callback_query_id": press.ID, "text": note}, nil)
	cleared := b.call(ctx, "editMessageReplyMarkup", struct {
		ChatID      int64    `json:"chat_id"`
		MessageID   int64    `json:"message_id"`
		ReplyMarkup keyboard `json:"reply_markup"`
	}{b.ChatID, press.MessageID, keyboard{[][]button{}}}, nil)
	return errors.Join(acknowledged, cleared)
}

func (d Decision) String() string {
	verdict := "d"
	if d.Allow {
		verdict = "a"
	}
	return verdict + ":" + strconv.FormatInt(d.ApprovalID, 10) + ":" + d.HashPrefix
}

func ParseDecision(data string) (Decision, error) {
	parts := strings.Split(data, ":")
	if len(parts) != 3 {
		return Decision{}, errors.New("telegram: button data is not a decision")
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	d := Decision{parts[0] == "a", id, parts[2]}
	if err != nil || id < 1 || len(d.HashPrefix) != hashPrefixLen || strings.Trim(d.HashPrefix, "0123456789abcdef") != "" || d.String() != data {
		return Decision{}, errors.New("telegram: button data is not a decision")
	}
	return d, nil
}

var escaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

func escape(text string) string { return escaper.Replace(text) }

var (
	bulletLine  = regexp.MustCompile(`^(\s*)[-*] (.*)$`)
	headingLine = regexp.MustCompile(`^#{1,6} +(.+)$`)
)

// HTML renders the markdown models write as the HTML subset of the Bot API. Every tag it opens is closed, and every other <, > and & is escaped.
func HTML(markdown string) string {
	lines := strings.Split(markdown, "\n")
	out := make([]string, 0, len(lines))
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			var code []string
			for i++; i < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[i]), "```"); i++ {
				code = append(code, lines[i])
			}
			out = append(out, "<pre>"+escape(strings.Join(code, "\n"))+"</pre>")
			continue
		}
		if m := headingLine.FindStringSubmatch(line); m != nil {
			out = append(out, "<b>"+inline(strings.ReplaceAll(m[1], "**", ""), true, false)+"</b>")
			continue
		}
		if m := bulletLine.FindStringSubmatch(line); m != nil {
			line = m[1] + "• " + m[2]
		}
		out = append(out, inline(line, false, false))
	}
	return strings.Join(out, "\n")
}

func inline(s string, inBold, inItalic bool) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		rest := s[i:]
		switch {
		case rest[0] == '`':
			if end := strings.IndexByte(rest[1:], '`'); end > 0 {
				b.WriteString("<code>" + escape(rest[1:1+end]) + "</code>")
				i += end + 2
				continue
			}
		case !inBold && strings.HasPrefix(rest, "**"):
			if end := strings.Index(rest[2:], "**"); end > 0 {
				b.WriteString("<b>" + inline(rest[2:2+end], true, inItalic) + "</b>")
				i += end + 4
				continue
			}
		case !inItalic && (rest[0] == '*' || rest[0] == '_') && len(rest) > 1 && rest[1] != ' ' && rest[1] != rest[0]:
			if content, ok := italicSpan(s, i); ok {
				b.WriteString("<i>" + inline(content, inBold, true) + "</i>")
				i += len(content) + 2
				continue
			}
		case rest[0] == '[':
			if text, url, size, ok := link(rest); ok {
				b.WriteString(`<a href="` + strings.ReplaceAll(escape(url), `"`, "&quot;") + `">` + escape(text) + "</a>")
				i += size
				continue
			}
		}
		switch rest[0] {
		case '&', '<', '>':
			b.WriteString(escape(rest[:1]))
		default:
			b.WriteByte(rest[0])
		}
		i++
	}
	return b.String()
}

func isWordByte(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

// An underscore opens italics only at a word edge, so snake_case stays text.
func italicSpan(s string, open int) (string, bool) {
	mark := s[open]
	if mark == '_' && open > 0 && isWordByte(s[open-1]) {
		return "", false
	}
	for j := open + 2; j < len(s); j++ {
		if s[j] != mark || s[j-1] == ' ' || mark == '_' && j+1 < len(s) && isWordByte(s[j+1]) {
			continue
		}
		return s[open+1 : j], true
	}
	return "", false
}

func link(s string) (text, url string, size int, ok bool) {
	mid := strings.Index(s, "](")
	if mid < 2 || strings.ContainsAny(s[1:mid], "[\n") {
		return "", "", 0, false
	}
	end := strings.IndexByte(s[mid+2:], ')')
	if end < 0 {
		return "", "", 0, false
	}
	url = s[mid+2 : mid+2+end]
	if !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://") || strings.ContainsAny(url, " \n") {
		return "", "", 0, false
	}
	return s[1:mid], url, mid + 3 + end, true
}

// suffixHTML is appended to the last message, and its length counts against the limit.
func (b Bot) send(ctx context.Context, text string, render func(string) string, suffixHTML string, buttons *keyboard) error {
	if text == "" {
		return errors.New("telegram: empty message")
	}
	parts := split(text, messageUnits-len(utf16.Encode([]rune(suffixHTML))))
	for i, part := range parts {
		message := struct {
			ChatID      int64     `json:"chat_id"`
			Text        string    `json:"text"`
			ParseMode   string    `json:"parse_mode"`
			ReplyMarkup *keyboard `json:"reply_markup,omitempty"`
		}{ChatID: b.ChatID, Text: render(part), ParseMode: "HTML"}
		if i == len(parts)-1 {
			message.Text += suffixHTML
			message.ReplyMarkup = buttons
		}
		if err := b.call(ctx, "sendMessage", message, nil); err != nil {
			return err
		}
	}
	return nil
}

func split(text string, limitUnits int) []string {
	var parts []string
	start, units := 0, 0
	for i, r := range text {
		n := utf16.RuneLen(r)
		if units+n > limitUnits {
			parts = append(parts, text[start:i])
			start, units = i, 0
		}
		units += n
	}
	return append(parts, text[start:])
}

func (b Bot) call(ctx context.Context, method string, params, result any) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	body, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("telegram: %s: %w", method, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.BaseURL+"/bot"+b.Token+"/"+method, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("telegram: %s: the base URL and the token do not form a URL", method)
	}
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{
		Transport:     b.Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		// The URL holds the bot token, and Client.Do documents every error it returns as a *url.Error that prints it.
		return fmt.Errorf("telegram: %s: %w", method, err.(*url.Error).Err)
	}
	defer resp.Body.Close()

	var envelope struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		ErrorCode   int             `json:"error_code"`
		Description string          `json:"description"`
		Parameters  struct {
			RetryAfterSeconds int64 `json:"retry_after"`
		} `json:"parameters"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		return fmt.Errorf("telegram: %s: status %d: %w", method, resp.StatusCode, err)
	}
	if !envelope.OK {
		return fmt.Errorf("telegram: %s: %w", method, &Error{
			Code:        envelope.ErrorCode,
			Description: envelope.Description,
			RetryAfter:  time.Duration(envelope.Parameters.RetryAfterSeconds) * time.Second,
		})
	}
	if result == nil {
		return nil
	}
	if err := json.Unmarshal(envelope.Result, result); err != nil {
		return fmt.Errorf("telegram: %s: result: %w", method, err)
	}
	return nil
}
