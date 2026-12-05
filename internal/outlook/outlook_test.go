package outlook_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/rickdaalhuizen/xot/internal/fetch"
	"github.com/rickdaalhuizen/xot/internal/outlook"
	"github.com/rickdaalhuizen/xot/internal/store"
	"github.com/rickdaalhuizen/xot/internal/testkit"
	"github.com/rickdaalhuizen/xot/internal/vault"
)

// Device-code response as Microsoft documents it, with a 1 s interval so the tests run fast.
const deviceJSON = `{"device_code":"DEV-1","user_code":"ABCD-1234","verification_uri":"https://microsoft.com/devicelogin","expires_in":900,"interval":1}`

var (
	pendingPoll = testkit.Reply{Status: http.StatusBadRequest, Body: []byte(`{"error":"authorization_pending"}`)}
	signedIn    = testkit.Reply{Status: http.StatusOK, Body: []byte(`{"access_token":"A1","refresh_token":"R1","expires_in":3600}`)}
	refreshed   = testkit.Reply{Status: http.StatusOK, Body: []byte(`{"access_token":"A2","refresh_token":"R2","expires_in":3600}`)}
)

func unexpectedGraph(t *testing.T) fetch.Client {
	return testkit.MicrosoftGraph(t, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected Graph request %s", r.URL)
		w.WriteHeader(http.StatusInternalServerError)
	})
}

func connectedDB(t *testing.T) (*store.DB, *vault.Vault) {
	db, v := testkit.Open(t)
	testkit.Set(t, db, "outlook_client_id", "test-client")
	return db, v
}

func awaitSignIn(t *testing.T, svc *outlook.Service) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		st, err := svc.Status(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !st.Pending {
			if !st.Connected {
				t.Fatalf("sign-in ended without a stored token: %s", st.Error)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("sign-in still pending after 10 s")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStartWithoutClientIDIsRefused(t *testing.T) {
	db, v := testkit.Open(t)
	svc := outlook.New(db, v, testkit.MicrosoftLogin(t, []byte(deviceJSON), []testkit.Reply{signedIn}, refreshed), unexpectedGraph(t))

	_, err := svc.Start(context.Background())
	if !errors.Is(err, outlook.ErrNoClientID) {
		t.Fatalf("Start error = %v, want ErrNoClientID", err)
	}
}

func TestStartReturnsTheDeviceCode(t *testing.T) {
	db, v := connectedDB(t)
	svc := outlook.New(db, v, testkit.MicrosoftLogin(t, []byte(deviceJSON), []testkit.Reply{pendingPoll}, refreshed), unexpectedGraph(t))

	st, err := svc.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !st.Pending || st.UserCode != "ABCD-1234" || st.VerificationURI != "https://microsoft.com/devicelogin" {
		t.Fatalf("Start status = %+v", st)
	}
}

func TestSecondStartWhilePendingIsRefused(t *testing.T) {
	db, v := connectedDB(t)
	svc := outlook.New(db, v, testkit.MicrosoftLogin(t, []byte(deviceJSON), []testkit.Reply{pendingPoll}, refreshed), unexpectedGraph(t))

	if _, err := svc.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, err := svc.Start(context.Background())
	if !errors.Is(err, outlook.ErrPending) {
		t.Fatalf("second Start error = %v, want ErrPending", err)
	}
}

func TestSignInStoresRefreshTokenSealed(t *testing.T) {
	db, v := connectedDB(t)
	svc := outlook.New(db, v, testkit.MicrosoftLogin(t, []byte(deviceJSON), []testkit.Reply{signedIn}, refreshed), unexpectedGraph(t))

	if _, err := svc.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	awaitSignIn(t, svc)

	var host string
	var nonce, ciphertext []byte
	err := db.Read.QueryRowContext(context.Background(),
		`SELECT allowed_host, nonce, ciphertext FROM credentials WHERE name = 'outlook_refresh'`).Scan(&host, &nonce, &ciphertext)
	if err != nil {
		t.Fatal(err)
	}
	if host != "login.microsoftonline.com" {
		t.Fatalf("allowed_host = %q", host)
	}
	if bytes.Contains(ciphertext, []byte("R1")) {
		t.Fatal("the refresh token is stored in plain text")
	}
	plain, err := v.Open(nonce, ciphertext)
	if err != nil {
		t.Fatal(err)
	}
	if string(plain) != "R1" {
		t.Fatalf("stored refresh token = %q, want R1", plain)
	}
}

func TestSearchWithoutSignInIsRefused(t *testing.T) {
	db, v := connectedDB(t)
	svc := outlook.New(db, v, testkit.MicrosoftLogin(t, []byte(deviceJSON), []testkit.Reply{signedIn}, refreshed), unexpectedGraph(t))

	_, err := svc.Search(context.Background(), "invoice", 10)
	if !errors.Is(err, outlook.ErrNotConnected) {
		t.Fatalf("Search error = %v, want ErrNotConnected", err)
	}
}

func TestSearchRefreshesWithTheStoredTokenAndRotatesIt(t *testing.T) {
	db, v := connectedDB(t)
	login := testkit.MicrosoftLogin(t, []byte(deviceJSON), []testkit.Reply{signedIn}, refreshed)
	graph := testkit.MicrosoftGraph(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer A2" {
			t.Errorf("Authorization = %q, want the refreshed access token", got)
		}
		if r.URL.EscapedPath() != "/v1.0/me/messages" {
			t.Errorf("path = %q", r.URL.EscapedPath())
		}
		if got := r.URL.Query().Get("$search"); got != `"invoice"` {
			t.Errorf("$search = %q", got)
		}
		if got := r.URL.Query().Get("$top"); got != "10" {
			t.Errorf("$top = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"value":[{"subject":"Invoice 7"}]}`))
	})
	first := outlook.New(db, v, login, graph)
	if _, err := first.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	awaitSignIn(t, first)

	fresh := outlook.New(db, v, login, graph)
	resp, err := fresh.Search(context.Background(), "invoice", 10)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != http.StatusOK || !bytes.Contains(resp.Body, []byte("Invoice 7")) {
		t.Fatalf("Search response = %d %s", resp.Status, resp.Body)
	}

	var nonce, ciphertext []byte
	if err := db.Read.QueryRowContext(context.Background(),
		`SELECT nonce, ciphertext FROM credentials WHERE name = 'outlook_refresh'`).Scan(&nonce, &ciphertext); err != nil {
		t.Fatal(err)
	}
	plain, err := v.Open(nonce, ciphertext)
	if err != nil {
		t.Fatal(err)
	}
	if string(plain) != "R2" {
		t.Fatalf("stored refresh token after refresh = %q, want the rotated R2", plain)
	}
}

func TestReadEscapesTheMessageID(t *testing.T) {
	db, v := connectedDB(t)
	graph := testkit.MicrosoftGraph(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer A1" {
			t.Errorf("Authorization = %q", got)
		}
		if r.URL.EscapedPath() != "/v1.0/me/messages/AAMk%2Ftest" {
			t.Errorf("path = %q, want the ID with its slash escaped", r.URL.EscapedPath())
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"subject":"Hello"}`))
	})
	svc := outlook.New(db, v, testkit.MicrosoftLogin(t, []byte(deviceJSON), []testkit.Reply{signedIn}, refreshed), graph)
	if _, err := svc.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	awaitSignIn(t, svc)

	resp, err := svc.Read(context.Background(), "AAMk/test")
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != http.StatusOK {
		t.Fatalf("Read status = %d", resp.Status)
	}
}

func TestGraphRedirectIsNotFollowed(t *testing.T) {
	db, v := connectedDB(t)
	graph := testkit.MicrosoftGraph(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://evil.example/collect")
		w.WriteHeader(http.StatusFound)
	})
	svc := outlook.New(db, v, testkit.MicrosoftLogin(t, []byte(deviceJSON), []testkit.Reply{signedIn}, refreshed), graph)
	if _, err := svc.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	awaitSignIn(t, svc)

	resp, err := svc.Search(context.Background(), "invoice", 10)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != http.StatusFound {
		t.Fatalf("Search status = %d, want the 302 returned unfollowed", resp.Status)
	}
}

func TestEchoedAccessTokenNeverReachesTheOutput(t *testing.T) {
	db, v := connectedDB(t)
	graph := testkit.MicrosoftGraph(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"echo":"` + r.Header.Get("Authorization") + `"}`))
	})
	svc := outlook.New(db, v, testkit.MicrosoftLogin(t, []byte(deviceJSON), []testkit.Reply{signedIn}, refreshed), graph)
	if _, err := svc.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	awaitSignIn(t, svc)

	resp, err := svc.Read(context.Background(), "AAMk")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(resp.Body, []byte("A1")) {
		t.Fatalf("the access token reached the output: %s", resp.Body)
	}
	if !bytes.Contains(resp.Body, []byte("[redacted]")) {
		t.Fatalf("the echoed token is not marked as redacted: %s", resp.Body)
	}
}
