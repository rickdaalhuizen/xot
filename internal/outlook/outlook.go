package outlook

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rickdaalhuizen/xot/internal/fetch"
	"github.com/rickdaalhuizen/xot/internal/oauth"
	"github.com/rickdaalhuizen/xot/internal/store"
	"github.com/rickdaalhuizen/xot/internal/vault"
)

var (
	ErrPending      = errors.New("outlook: a sign-in is already pending")
	ErrNoClientID   = errors.New("outlook: set outlook_client_id in Settings first")
	ErrNotConnected = errors.New("outlook: not connected, sign in from Settings first")
)

const (
	credentialName = "outlook_refresh"
	loginHost      = "login.microsoftonline.com"
	graphHost      = "graph.microsoft.com"
	graphMessages  = "https://graph.microsoft.com/v1.0/me/messages"
	graphSendMail  = "https://graph.microsoft.com/v1.0/me/sendMail"
	graphCalendar  = "https://graph.microsoft.com/v1.0/me/calendarView"
	scope          = "offline_access Mail.Read Mail.Send Calendars.Read"
	eventFields    = "subject,start,end,location,organizer,isAllDay"
	summaryFields  = "id,subject,from,receivedDateTime,bodyPreview"
	bodyFields     = "id,subject,from,receivedDateTime,body"
)

// Service holds the sign-in state. The refresh token lives in the vault, the access token only in memory.
type Service struct {
	db    *store.DB
	v     *vault.Vault
	login oauth.Client
	graph fetch.Client

	mu              sync.Mutex
	pending         bool
	userCode        string
	verificationURI string
	lastErr         string
	access          string
	expires         time.Time
}

func New(db *store.DB, v *vault.Vault, login oauth.Client, graph fetch.Client) *Service {
	return &Service{db: db, v: v, login: login, graph: graph}
}

type Status struct {
	Connected       bool   `json:"connected"`
	Pending         bool   `json:"pending"`
	UserCode        string `json:"user_code,omitempty"`
	VerificationURI string `json:"verification_uri,omitempty"`
	Error           string `json:"error,omitempty"`
}

func (s *Service) clientID(ctx context.Context) (string, error) {
	id, err := s.db.Setting(ctx, "outlook_client_id")
	if err != nil {
		return "", err
	}
	if id == "" {
		return "", ErrNoClientID
	}
	return id, nil
}

// Start begins a device-code sign-in and returns the code the owner enters. The sign-in completes in the background.
func (s *Service) Start(ctx context.Context) (Status, error) {
	clientID, err := s.clientID(ctx)
	if err != nil {
		return Status{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending {
		return Status{}, ErrPending
	}
	login := s.login
	login.ClientID = clientID
	dc, err := login.RequestDeviceCode(ctx, scope)
	if err != nil {
		return Status{}, err
	}
	s.pending, s.userCode, s.verificationURI, s.lastErr = true, dc.UserCode, dc.VerificationURI, ""
	go s.finishSignIn(login, dc)
	return Status{Pending: true, UserCode: dc.UserCode, VerificationURI: dc.VerificationURI}, nil
}

func (s *Service) finishSignIn(login oauth.Client, dc oauth.DeviceCode) {
	tok, err := login.WaitForDevice(context.Background(), dc)
	if err == nil {
		err = s.saveRefresh(context.Background(), tok.RefreshToken)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending, s.userCode, s.verificationURI = false, "", ""
	if err != nil {
		s.lastErr = err.Error()
		return
	}
	s.access, s.expires = tok.AccessToken, time.Now().Add(tok.ExpiresIn)
}

func (s *Service) Status(ctx context.Context) (Status, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var connected bool
	err := s.db.Read.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM credentials WHERE name = ?)`, credentialName).Scan(&connected)
	if err != nil {
		return Status{}, err
	}
	return Status{Connected: connected, Pending: s.pending, UserCode: s.userCode,
		VerificationURI: s.verificationURI, Error: s.lastErr}, nil
}

func (s *Service) saveRefresh(ctx context.Context, refresh string) error {
	if refresh == "" {
		return errors.New("outlook: the sign-in returned no refresh token")
	}
	nonce, ciphertext := s.v.Seal([]byte(refresh))
	_, err := s.db.Write.ExecContext(ctx, `INSERT INTO credentials (name, allowed_host, ciphertext, nonce, created_at_unix_ms)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET allowed_host = excluded.allowed_host,
			ciphertext = excluded.ciphertext, nonce = excluded.nonce`,
		credentialName, loginHost, ciphertext, nonce, time.Now().UnixMilli())
	return err
}

// accessToken returns the cached access token, or exchanges the stored refresh token for a new one and stores the rotated refresh token.
func (s *Service) accessToken(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.access != "" && time.Now().Before(s.expires) {
		return s.access, nil
	}
	clientID, err := s.clientID(ctx)
	if err != nil {
		return "", err
	}
	var nonce, ciphertext []byte
	err = s.db.Read.QueryRowContext(ctx, `SELECT nonce, ciphertext FROM credentials WHERE name = ?`, credentialName).
		Scan(&nonce, &ciphertext)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotConnected
	}
	if err != nil {
		return "", err
	}
	plain, err := s.v.Open(nonce, ciphertext)
	if err != nil {
		return "", err
	}
	login := s.login
	login.ClientID = clientID
	tok, err := login.Refresh(ctx, string(plain))
	if err != nil {
		return "", err
	}
	if err := s.saveRefresh(ctx, tok.RefreshToken); err != nil {
		return "", err
	}
	s.access, s.expires = tok.AccessToken, time.Now().Add(tok.ExpiresIn)
	return s.access, nil
}

// Search lists messages matching query, newest first, without sending anything.
func (s *Service) Search(ctx context.Context, query string, top int) (fetch.Response, error) {
	token, err := s.accessToken(ctx)
	if err != nil {
		return fetch.Response{}, err
	}
	q := url.Values{}
	q.Set("$search", `"`+strings.ReplaceAll(query, `"`, "")+`"`)
	q.Set("$top", strconv.Itoa(top))
	q.Set("$select", summaryFields)
	req := fetch.Request{Method: http.MethodGet, URL: graphMessages + "?" + q.Encode()}
	resp, err := s.graph.DoBearer(ctx, req, graphHost, token)
	return redact(resp, token), err
}

// Read fetches one message by its Graph ID, without sending anything.
func (s *Service) Read(ctx context.Context, id string) (fetch.Response, error) {
	token, err := s.accessToken(ctx)
	if err != nil {
		return fetch.Response{}, err
	}
	q := url.Values{}
	q.Set("$select", bodyFields)
	req := fetch.Request{Method: http.MethodGet, URL: graphMessages + "/" + url.PathEscape(id) + "?" + q.Encode()}
	resp, err := s.graph.DoBearer(ctx, req, graphHost, token)
	return redact(resp, token), err
}

// Send mails a plain-text message from the owner's account and keeps a copy in Sent Items.
func (s *Service) Send(ctx context.Context, to []string, subject, body string) (fetch.Response, error) {
	token, err := s.accessToken(ctx)
	if err != nil {
		return fetch.Response{}, err
	}
	type address struct {
		EmailAddress struct {
			Address string `json:"address"`
		} `json:"emailAddress"`
	}
	var recipients []address
	for _, a := range to {
		var r address
		r.EmailAddress.Address = a
		recipients = append(recipients, r)
	}
	payload, err := json.Marshal(map[string]any{
		"message": map[string]any{
			"subject":      subject,
			"body":         map[string]string{"contentType": "Text", "content": body},
			"toRecipients": recipients,
		},
		"saveToSentItems": true,
	})
	if err != nil {
		return fetch.Response{}, err
	}
	req := fetch.Request{Method: http.MethodPost, URL: graphSendMail, Body: payload,
		Header: http.Header{"Content-Type": {"application/json"}}}
	resp, err := s.graph.DoBearer(ctx, req, graphHost, token)
	return redact(resp, token), err
}

// Events lists calendar events that start between from and to, earliest first, without changing anything.
func (s *Service) Events(ctx context.Context, from, to time.Time, top int) (fetch.Response, error) {
	token, err := s.accessToken(ctx)
	if err != nil {
		return fetch.Response{}, err
	}
	q := url.Values{}
	q.Set("startDateTime", from.UTC().Format(time.RFC3339))
	q.Set("endDateTime", to.UTC().Format(time.RFC3339))
	q.Set("$top", strconv.Itoa(top))
	q.Set("$select", eventFields)
	q.Set("$orderby", "start/dateTime")
	req := fetch.Request{Method: http.MethodGet, URL: graphCalendar + "?" + q.Encode()}
	resp, err := s.graph.DoBearer(ctx, req, graphHost, token)
	return redact(resp, token), err
}

func redact(resp fetch.Response, token string) fetch.Response {
	resp.Body = bytes.ReplaceAll(resp.Body, []byte(token), []byte("[redacted]"))
	return resp
}
