package oauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	requestTimeout  = 30 * time.Second
	maxResponseSize = 1 << 20
	defaultInterval = 5 * time.Second
	slowDownStep    = 5 * time.Second
	devicePollGrant = "urn:ietf:params:oauth:grant-type:device_code"
)

var (
	errRequest  = errors.New("oauth: token request failed")
	errRead     = errors.New("oauth: response read failed")
	errResponse = errors.New("oauth: invalid response")
)

type Client struct {
	AuthURL      string
	DeviceURL    string
	TokenURL     string
	ClientID     string
	ClientSecret string
	Transport    http.RoundTripper
}

type DeviceCode struct {
	DeviceCode      string
	UserCode        string
	VerificationURI string
	ExpiresIn       time.Duration
	Interval        time.Duration
}

type Token struct {
	AccessToken  string
	RefreshToken string
	ExpiresIn    time.Duration
}

type Error struct {
	Code        string
	Description string
}

func (e *Error) Error() string {
	if e.Description == "" {
		return "oauth: " + e.Code
	}
	return "oauth: " + e.Code + ": " + e.Description
}

type deviceResponse struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURI string `json:"verification_uri"`
	ExpiresIn       int    `json:"expires_in"`
	Interval        int    `json:"interval"`
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
}

type errorResponse struct {
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

func (c Client) RequestDeviceCode(ctx context.Context, scope string) (DeviceCode, error) {
	form := c.clientForm()
	form.Set("scope", scope)
	var r deviceResponse
	if err := c.postJSON(ctx, c.DeviceURL, form, &r); err != nil {
		return DeviceCode{}, err
	}
	interval := time.Duration(r.Interval) * time.Second
	if interval == 0 {
		interval = defaultInterval
	}
	return DeviceCode{
		DeviceCode:      r.DeviceCode,
		UserCode:        r.UserCode,
		VerificationURI: r.VerificationURI,
		ExpiresIn:       time.Duration(r.ExpiresIn) * time.Second,
		Interval:        interval,
	}, nil
}

func (c Client) WaitForDevice(ctx context.Context, dc DeviceCode) (Token, error) {
	ctx, cancel := context.WithTimeout(ctx, dc.ExpiresIn)
	defer cancel()
	interval := dc.Interval
	for {
		select {
		case <-ctx.Done():
			return Token{}, ctx.Err()
		case <-time.After(interval):
		}
		tok, err := c.pollDevice(ctx, dc.DeviceCode)
		if err == nil {
			return tok, nil
		}
		var oerr *Error
		if !errors.As(err, &oerr) {
			return Token{}, err
		}
		switch oerr.Code {
		case "authorization_pending":
		case "slow_down":
			interval += slowDownStep
		default:
			return Token{}, err
		}
	}
}

func (c Client) pollDevice(ctx context.Context, deviceCode string) (Token, error) {
	form := c.clientForm()
	form.Set("grant_type", devicePollGrant)
	form.Set("device_code", deviceCode)
	return c.tokenRequest(ctx, form)
}

func (c Client) Refresh(ctx context.Context, refreshToken string) (Token, error) {
	form := c.clientForm()
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	tok, err := c.tokenRequest(ctx, form)
	if err != nil {
		return Token{}, err
	}
	if tok.RefreshToken == "" {
		tok.RefreshToken = refreshToken
	}
	return tok, nil
}

func (c Client) AuthCodeURL(redirectURI, scope, state, verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {c.ClientID},
		"redirect_uri":          {redirectURI},
		"scope":                 {scope},
		"state":                 {state},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
		"access_type":           {"offline"},
	}
	return c.AuthURL + "?" + q.Encode()
}

func (c Client) Exchange(ctx context.Context, redirectURI, code, verifier string) (Token, error) {
	form := c.clientForm()
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	form.Set("code_verifier", verifier)
	return c.tokenRequest(ctx, form)
}

func (c Client) clientForm() url.Values {
	form := url.Values{"client_id": {c.ClientID}}
	if c.ClientSecret != "" {
		form.Set("client_secret", c.ClientSecret)
	}
	return form
}

func (c Client) tokenRequest(ctx context.Context, form url.Values) (Token, error) {
	var r tokenResponse
	if err := c.postJSON(ctx, c.TokenURL, form, &r); err != nil {
		return Token{}, err
	}
	if r.AccessToken == "" {
		return Token{}, errResponse
	}
	return Token{
		AccessToken:  r.AccessToken,
		RefreshToken: r.RefreshToken,
		ExpiresIn:    time.Duration(r.ExpiresIn) * time.Second,
	}, nil
}

func (c Client) postJSON(ctx context.Context, endpoint string, form url.Values, out any) error {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return errRequest
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return errRequest
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize))
	if err != nil {
		return errRead
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if err := json.Unmarshal(body, out); err != nil {
			return errResponse
		}
		return nil
	}
	var e errorResponse
	if json.Unmarshal(body, &e) == nil && e.Error != "" {
		return &Error{Code: e.Error, Description: e.ErrorDescription}
	}
	return fmt.Errorf("oauth: unexpected status %d", resp.StatusCode)
}

func (c Client) httpClient() *http.Client {
	return &http.Client{
		Transport: c.Transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
