package gmail

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/mail"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/rickdaalhuizen/xot/internal/fetch"
	"github.com/rickdaalhuizen/xot/internal/store"
	"github.com/rickdaalhuizen/xot/internal/vault"
)

const (
	host            = "imap.gmail.com"
	credentialName  = "gmail"
	addressSetting  = "gmail_address"
	maxMessageBytes = 65536
	maxBodyBytes    = 20000
	sessionTimeout  = 30 * time.Second
)

var ErrNotConnected = errors.New("gmail: save the address and the app password in Settings first")

var uidPattern = regexp.MustCompile(`UID (\d+)`)

// Service reads Gmail over IMAP with an app password kept in the vault. It never writes, flags or deletes a message.
type Service struct {
	db   *store.DB
	v    *vault.Vault
	Dial func(ctx context.Context) (net.Conn, error)
}

func New(db *store.DB, v *vault.Vault) *Service {
	return &Service{db: db, v: v, Dial: func(ctx context.Context) (net.Conn, error) {
		d := tls.Dialer{Config: &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}}
		return d.DialContext(ctx, "tcp", net.JoinHostPort(host, "993"))
	}}
}

func (s *Service) credentials(ctx context.Context) (address, password string, err error) {
	address, err = s.db.Setting(ctx, addressSetting)
	if err != nil {
		return "", "", err
	}
	var nonce, ciphertext []byte
	err = s.db.Read.QueryRowContext(ctx, `SELECT nonce, ciphertext FROM credentials WHERE name = ?`, credentialName).Scan(&nonce, &ciphertext)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && address == "") {
		return "", "", ErrNotConnected
	}
	if err != nil {
		return "", "", err
	}
	plain, err := s.v.Open(nonce, ciphertext)
	if err != nil {
		return "", "", err
	}
	return address, string(plain), nil
}

// Connected reports whether an address and an app password are saved.
func (s *Service) Connected(ctx context.Context) (bool, error) {
	_, _, err := s.credentials(ctx)
	if errors.Is(err, ErrNotConnected) {
		return false, nil
	}
	return err == nil, err
}

type untagged struct {
	text     string
	literals [][]byte
}

type session struct {
	conn    net.Conn
	r       *bufio.Reader
	counter int
}

func (s *Service) open(ctx context.Context) (*session, error) {
	address, password, err := s.credentials(ctx)
	if err != nil {
		return nil, err
	}
	conn, err := s.Dial(ctx)
	if err != nil {
		return nil, fmt.Errorf("gmail: %w", err)
	}
	conn.SetDeadline(time.Now().Add(sessionTimeout))
	c := &session{conn: conn, r: bufio.NewReader(conn)}
	if _, err := c.line(); err != nil {
		conn.Close()
		return nil, err
	}
	if _, err := c.do("LOGIN "+quote(address)+" "+quote(password), nil); err != nil {
		conn.Close()
		return nil, errors.New("gmail: sign-in refused: check the address and the app password")
	}
	if _, err := c.do("EXAMINE INBOX", nil); err != nil {
		conn.Close()
		return nil, err
	}
	return c, nil
}

func (c *session) close() {
	c.do("LOGOUT", nil)
	c.conn.Close()
}

// quote returns an IMAP quoted string. A value that cannot be quoted would let the owner's input add commands, so it is replaced by an empty string and fails at the server.
func quote(v string) string {
	if strings.ContainsAny(v, "\"\\\r\n") {
		return `""`
	}
	return `"` + v + `"`
}

func (c *session) line() (string, error) {
	l, err := c.r.ReadString('\n')
	if err != nil {
		return "", fmt.Errorf("gmail: %w", err)
	}
	return strings.TrimRight(l, "\r\n"), nil
}

var literalSuffix = regexp.MustCompile(`\{(\d+)\}$`)

// do sends one command and returns the untagged responses. A non-nil literal is sent after the server's continuation.
func (c *session) do(cmd string, literal []byte) ([]untagged, error) {
	c.counter++
	tag := "x" + strconv.Itoa(c.counter)
	if _, err := fmt.Fprintf(c.conn, "%s %s\r\n", tag, cmd); err != nil {
		return nil, fmt.Errorf("gmail: %w", err)
	}
	var out []untagged
	for {
		l, err := c.line()
		if err != nil {
			return nil, err
		}
		switch {
		case strings.HasPrefix(l, tag+" "):
			if !strings.HasPrefix(l[len(tag)+1:], "OK") {
				return nil, fmt.Errorf("gmail: %s", l[len(tag)+1:])
			}
			return out, nil
		case strings.HasPrefix(l, "+") && literal != nil:
			if _, err := c.conn.Write(append(literal, '\r', '\n')); err != nil {
				return nil, fmt.Errorf("gmail: %w", err)
			}
			literal = nil
		case strings.HasPrefix(l, "* "):
			u := untagged{text: l}
			for {
				m := literalSuffix.FindStringSubmatch(u.text)
				if m == nil {
					break
				}
				n, _ := strconv.Atoi(m[1])
				if n > maxMessageBytes+4096 {
					return nil, errors.New("gmail: the server sent a literal that is too large")
				}
				data := make([]byte, n)
				if _, err := io.ReadFull(c.r, data); err != nil {
					return nil, fmt.Errorf("gmail: %w", err)
				}
				u.literals = append(u.literals, data)
				rest, err := c.line()
				if err != nil {
					return nil, err
				}
				u.text += " " + rest
			}
			out = append(out, u)
		}
	}
}

func (c *session) uidSearch(query string) ([]int, error) {
	res, err := c.do(fmt.Sprintf("UID SEARCH X-GM-RAW {%d}", len(query)), []byte(query))
	if err != nil {
		return nil, err
	}
	var uids []int
	for _, u := range res {
		fields := strings.Fields(u.text)
		if len(fields) < 2 || fields[1] != "SEARCH" {
			continue
		}
		for _, f := range fields[2:] {
			if n, err := strconv.Atoi(f); err == nil {
				uids = append(uids, n)
			}
		}
	}
	return uids, nil
}

// Search lists the newest top messages in INBOX that match a Gmail search query.
func (s *Service) Search(ctx context.Context, query string, top int) (fetch.Response, error) {
	c, err := s.open(ctx)
	if err != nil {
		return fetch.Response{}, err
	}
	defer c.close()
	uids, err := c.uidSearch(query)
	if err != nil {
		return fetch.Response{}, err
	}
	if len(uids) > top {
		uids = uids[len(uids)-top:]
	}
	if len(uids) == 0 {
		return textResponse("no messages match"), nil
	}
	set := make([]string, len(uids))
	for i, uid := range uids {
		set[i] = strconv.Itoa(uid)
	}
	res, err := c.do("UID FETCH "+strings.Join(set, ",")+" (UID BODY.PEEK[HEADER.FIELDS (FROM SUBJECT DATE)])", nil)
	if err != nil {
		return fetch.Response{}, err
	}
	var lines []string
	for i := len(res) - 1; i >= 0; i-- {
		u := res[i]
		m := uidPattern.FindStringSubmatch(u.text)
		if m == nil || len(u.literals) == 0 {
			continue
		}
		msg, err := mail.ReadMessage(bytes.NewReader(append(u.literals[0], '\r', '\n')))
		if err != nil {
			continue
		}
		lines = append(lines, fmt.Sprintf("id: %s\nfrom: %s\nsubject: %s\ndate: %s\n", m[1],
			decodeHeader(msg.Header.Get("From")), decodeHeader(msg.Header.Get("Subject")), msg.Header.Get("Date")))
	}
	return textResponse(strings.Join(lines, "\n")), nil
}

// Read returns one INBOX message by the id that Search returned: its headers and the text of its body.
func (s *Service) Read(ctx context.Context, id string) (fetch.Response, error) {
	uid, err := strconv.Atoi(id)
	if err != nil || uid < 1 {
		return fetch.Response{}, errors.New("gmail: the id is not a message id from mail search")
	}
	c, err := s.open(ctx)
	if err != nil {
		return fetch.Response{}, err
	}
	defer c.close()
	res, err := c.do(fmt.Sprintf("UID FETCH %d (UID BODY.PEEK[]<0.%d>)", uid, maxMessageBytes), nil)
	if err != nil {
		return fetch.Response{}, err
	}
	for _, u := range res {
		if len(u.literals) == 0 {
			continue
		}
		msg, err := mail.ReadMessage(bytes.NewReader(u.literals[0]))
		if err != nil {
			return fetch.Response{}, fmt.Errorf("gmail: %w", err)
		}
		body := bodyText(msg.Header.Get("Content-Type"), msg.Header.Get("Content-Transfer-Encoding"), msg.Body)
		if len(body) > maxBodyBytes {
			body = body[:maxBodyBytes]
		}
		return textResponse(fmt.Sprintf("from: %s\nsubject: %s\ndate: %s\n\n%s",
			decodeHeader(msg.Header.Get("From")), decodeHeader(msg.Header.Get("Subject")), msg.Header.Get("Date"),
			strings.ToValidUTF8(body, "�"))), nil
	}
	return fetch.Response{}, errors.New("gmail: no message with that id")
}

func textResponse(body string) fetch.Response {
	h := http.Header{}
	h.Set("Content-Type", "text/plain; charset=utf-8")
	return fetch.Response{URL: "imap://" + host + "/INBOX", Status: http.StatusOK, Header: h, Body: []byte(body)}
}

func decodeHeader(v string) string {
	out, err := new(mime.WordDecoder).DecodeHeader(v)
	if err != nil {
		return v
	}
	return out
}

// bodyText returns the first text part: plain text if there is one, else HTML reduced to text.
func bodyText(contentType, encoding string, r io.Reader) string {
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		mediaType = "text/plain"
	}
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "quoted-printable":
		r = quotedprintable.NewReader(r)
	case "base64":
		r = base64.NewDecoder(base64.StdEncoding, newlineStripper{r})
	}
	if strings.HasPrefix(mediaType, "multipart/") {
		mr := multipart.NewReader(r, params["boundary"])
		var html string
		for {
			p, err := mr.NextRawPart()
			if err != nil {
				return html
			}
			text := bodyText(p.Header.Get("Content-Type"), p.Header.Get("Content-Transfer-Encoding"), p)
			partType, _, _ := mime.ParseMediaType(p.Header.Get("Content-Type"))
			switch {
			case text == "":
			case partType == "" || partType == "text/plain" || strings.HasPrefix(partType, "multipart/"):
				return text
			case html == "":
				html = text
			}
		}
	}
	data, _ := io.ReadAll(io.LimitReader(r, maxMessageBytes))
	switch mediaType {
	case "text/plain":
		return string(data)
	case "text/html":
		return fetch.Text("text/html", data)
	}
	return ""
}

type newlineStripper struct{ r io.Reader }

func (n newlineStripper) Read(p []byte) (int, error) {
	count, err := n.r.Read(p)
	out := p[:0]
	for _, b := range p[:count] {
		if b != '\r' && b != '\n' {
			out = append(out, b)
		}
	}
	return len(out), err
}
