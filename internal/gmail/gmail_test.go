package gmail_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/rickdaalhuizen/xot/internal/gmail"
	"github.com/rickdaalhuizen/xot/internal/testkit"
)

const mimeMessage = "From: =?utf-8?q?Jos=C3=A9?= <jose@example.com>\r\nSubject: Invoice 7\r\nDate: Mon, 1 Jan 2026 10:00:00 +0000\r\n" +
	"Content-Type: multipart/alternative; boundary=BB\r\n\r\n" +
	"--BB\r\nContent-Type: text/html\r\n\r\n<p>html only</p>\r\n" +
	"--BB\r\nContent-Type: text/plain\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\nTotal =E2=82=AC40\r\n--BB--\r\n"

// fakeIMAP speaks just enough of RFC 3501 for the commands the service sends, and records every command line.
func fakeIMAP(t *testing.T, commands *[]string) func(context.Context) (net.Conn, error) {
	t.Helper()
	return func(context.Context) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			r := bufio.NewReader(server)
			fmt.Fprint(server, "* OK ready\r\n")
			for {
				line, err := r.ReadString('\n')
				if err != nil {
					return
				}
				line = strings.TrimRight(line, "\r\n")
				tag, cmd, _ := strings.Cut(line, " ")
				*commands = append(*commands, cmd)
				switch {
				case strings.HasPrefix(cmd, "LOGIN"):
					if !strings.Contains(cmd, `"app-pass"`) {
						fmt.Fprintf(server, "%s NO bad credentials\r\n", tag)
						continue
					}
				case strings.HasPrefix(cmd, "UID SEARCH X-GM-RAW {"):
					fmt.Fprint(server, "+ go\r\n")
					q, _ := r.ReadString('\n')
					*commands = append(*commands, "query="+strings.TrimSpace(q))
					fmt.Fprint(server, "* SEARCH 4 9 12\r\n")
				case strings.HasPrefix(cmd, "UID FETCH 9,12"):
					for _, uid := range []int{9, 12} {
						h := fmt.Sprintf("Subject: Mail %d\r\nFrom: a@example.com\r\n\r\n", uid)
						fmt.Fprintf(server, "* %d FETCH (UID %d BODY[HEADER.FIELDS (FROM SUBJECT DATE)] {%d}\r\n%s)\r\n", uid, uid, len(h), h)
					}
				case strings.HasPrefix(cmd, "UID FETCH 12 (UID BODY.PEEK[]"):
					fmt.Fprintf(server, "* 1 FETCH (UID 12 BODY[]<0> {%d}\r\n%s)\r\n", len(mimeMessage), mimeMessage)
				case strings.HasPrefix(cmd, "LOGOUT"):
					fmt.Fprintf(server, "%s OK bye\r\n", tag)
					return
				}
				fmt.Fprintf(server, "%s OK done\r\n", tag)
			}
		}()
		return client, nil
	}
}

func connected(t *testing.T) (*gmail.Service, *[]string) {
	t.Helper()
	db, v := testkit.Open(t)
	testkit.Set(t, db, "gmail_address", "me@gmail.com")
	nonce, ciphertext := v.Seal([]byte("app-pass"))
	if _, err := db.Write.Exec(`INSERT INTO credentials (name, allowed_host, ciphertext, nonce, created_at_unix_ms)
		VALUES ('gmail', 'imap.gmail.com', ?, ?, 0)`, ciphertext, nonce); err != nil {
		t.Fatal(err)
	}
	var commands []string
	s := gmail.New(db, v)
	s.Dial = fakeIMAP(t, &commands)
	return s, &commands
}

func TestSearchReturnsTheNewestTopMessagesNewestFirst(t *testing.T) {
	s, commands := connected(t)

	resp, err := s.Search(context.Background(), "from:jose Invoice", 2)
	if err != nil {
		t.Fatal(err)
	}
	body := string(resp.Body)
	if strings.Contains(body, "id: 4") {
		t.Errorf("body = %q, the oldest of three matches must be dropped for top 2", body)
	}
	if i, j := strings.Index(body, "id: 12"), strings.Index(body, "id: 9"); i < 0 || j < 0 || i > j {
		t.Errorf("body = %q, want id 12 before id 9", body)
	}
	if !strings.Contains(strings.Join(*commands, "|"), "query=from:jose Invoice") {
		t.Errorf("commands = %v, the query must reach the server as a literal", *commands)
	}
}

func TestReadDecodesTheHeaderAndPrefersThePlainTextPart(t *testing.T) {
	s, _ := connected(t)

	resp, err := s.Read(context.Background(), "12")
	if err != nil {
		t.Fatal(err)
	}
	body := string(resp.Body)
	for _, want := range []string{"José", "Invoice 7", "Total €40"} {
		if !strings.Contains(body, want) {
			t.Errorf("body = %q, want it to contain %q", body, want)
		}
	}
	if strings.Contains(body, "html only") {
		t.Errorf("body = %q, the HTML part must lose to the plain part", body)
	}
}

func TestOnlyReadCommandsAreSent(t *testing.T) {
	s, commands := connected(t)
	if _, err := s.Search(context.Background(), "x", 5); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Read(context.Background(), "12"); err != nil {
		t.Fatal(err)
	}
	for _, c := range *commands {
		verb := strings.Fields(c + " ")[0]
		switch verb {
		case "LOGIN", "EXAMINE", "LOGOUT", "query=x":
		case "UID":
			if f := strings.Fields(c); f[1] != "SEARCH" && f[1] != "FETCH" {
				t.Errorf("command %q is not a read", c)
			}
			if strings.Contains(c, "BODY[") {
				t.Errorf("command %q marks the message as read: use BODY.PEEK", c)
			}
		default:
			t.Errorf("command %q is not a read", c)
		}
	}
}

func TestReadRefusesAnIDThatIsNotANumber(t *testing.T) {
	s, commands := connected(t)

	if _, err := s.Read(context.Background(), "1 STORE 1 +FLAGS (\\Deleted)"); err == nil {
		t.Fatal("Read accepted an id that carries a command")
	}
	if len(*commands) != 0 {
		t.Errorf("commands = %v, a bad id must not reach the server", *commands)
	}
}

func TestWrongPasswordFailsWithoutEchoingIt(t *testing.T) {
	db, v := testkit.Open(t)
	testkit.Set(t, db, "gmail_address", "me@gmail.com")
	nonce, ciphertext := v.Seal([]byte("wrong"))
	db.Write.Exec(`INSERT INTO credentials (name, allowed_host, ciphertext, nonce, created_at_unix_ms) VALUES ('gmail', 'imap.gmail.com', ?, ?, 0)`, ciphertext, nonce)
	var commands []string
	s := gmail.New(db, v)
	s.Dial = fakeIMAP(t, &commands)

	_, err := s.Search(context.Background(), "x", 5)
	if err == nil || strings.Contains(err.Error(), "wrong") {
		t.Fatalf("err = %v, want a sign-in failure that does not contain the password", err)
	}
}

func TestSearchWithoutSavedCredentialsIsNotConnected(t *testing.T) {
	db, v := testkit.Open(t)
	_, err := gmail.New(db, v).Search(context.Background(), "x", 5)
	if !errors.Is(err, gmail.ErrNotConnected) {
		t.Fatalf("err = %v, want gmail.ErrNotConnected", err)
	}
}
