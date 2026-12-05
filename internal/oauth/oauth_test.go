package oauth_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rickdaalhuizen/xot/internal/oauth"
)

const (
	deviceURL = "https://login.example.test/common/oauth2/v2.0/devicecode"
	tokenURL  = "https://login.example.test/common/oauth2/v2.0/token"
	clientID  = "00001111-aaaa-2222-bbbb-3333cccc4444"

	clientSecretMarker = "MARKER-client-secret-1f2e"
	refreshMarker      = "MARKER-refresh-token-3c4d"
	codeMarker         = "MARKER-auth-code-5a6b"
	verifierMarker     = "MARKER-verifier-7e8f"
	deviceCodeMarker   = "MARKER-device-code-9a0b"

	documentedAccessToken = "eyJ0eXAiOiJKV1QiLCJhbGciOiJSUzI1NiIsIng1dCI6Ik5HVEZ2ZEstZnl0aEV1Q"
	documentedRefresh     = "AwABAAAAvPM1KaPlrEqdFSBzjqfTGAMxZGUTdM0t4B4"

	// RFC 7636 appendix B
	rfc7636Verifier  = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	rfc7636Challenge = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../../testdata/oauth_" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func reply(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func readForm(t *testing.T, r *http.Request) url.Values {
	t.Helper()
	if r.Method != http.MethodPost {
		t.Errorf("method = %s, want POST", r.Method)
	}
	if ct := r.Header.Get("Content-Type"); ct != "application/x-www-form-urlencoded" {
		t.Errorf("Content-Type = %q", ct)
	}
	b, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	form, err := url.ParseQuery(string(b))
	if err != nil {
		t.Fatal(err)
	}
	return form
}

func wantForm(t *testing.T, got, want url.Values) {
	t.Helper()
	if !maps.EqualFunc(got, want, slices.Equal) {
		t.Errorf("form = %v, want %v", got, want)
	}
}

func TestRequestDeviceCodeSendsDocumentedFormWithoutSecretWhenEmpty(t *testing.T) {
	c := oauth.Client{
		DeviceURL: deviceURL,
		ClientID:  clientID,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() != deviceURL {
				t.Errorf("URL = %s", r.URL)
			}
			if d, ok := r.Context().Deadline(); !ok || time.Until(d) > 30*time.Second || time.Until(d) < 29*time.Second {
				t.Errorf("request deadline = %v, %v, want about 30s", d, ok)
			}
			wantForm(t, readForm(t, r), url.Values{
				"client_id": {clientID},
				"scope":     {"offline_access https://graph.microsoft.com/Mail.Read"},
			})
			return reply(200, fixture(t, "microsoft_device_code")), nil
		}),
	}

	got, err := c.RequestDeviceCode(context.Background(), "offline_access https://graph.microsoft.com/Mail.Read")
	if err != nil {
		t.Fatal(err)
	}
	want := oauth.DeviceCode{
		DeviceCode:      deviceCodeMarkerFixture,
		UserCode:        "GJ3K-9QWR",
		VerificationURI: "https://microsoft.com/devicelogin",
		ExpiresIn:       15 * time.Minute,
		Interval:        5 * time.Second,
	}
	if got != want {
		t.Errorf("DeviceCode = %+v, want %+v", got, want)
	}
}

const deviceCodeMarkerFixture = "GMMhmHCXhWEzkobqIHGG_EnNYYsAkukHspeYUk9E8"

func TestRequestDeviceCodeSendsClientSecretWhenSet(t *testing.T) {
	c := oauth.Client{
		DeviceURL:    deviceURL,
		ClientID:     clientID,
		ClientSecret: "s3cret-value",
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			wantForm(t, readForm(t, r), url.Values{
				"client_id":     {clientID},
				"client_secret": {"s3cret-value"},
				"scope":         {"user.read"},
			})
			return reply(200, fixture(t, "microsoft_device_code")), nil
		}),
	}
	if _, err := c.RequestDeviceCode(context.Background(), "user.read"); err != nil {
		t.Fatal(err)
	}
}

func TestWaitForDeviceSpacesPollsByIntervalUntilSuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pending := fixture(t, "microsoft_device_pending")
		start := time.Now()
		var polls []time.Duration
		c := oauth.Client{
			TokenURL: tokenURL,
			ClientID: clientID,
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				polls = append(polls, time.Since(start))
				form := readForm(t, r)
				if form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" || form.Get("device_code") != deviceCodeMarkerFixture {
					t.Errorf("poll form = %v", form)
				}
				if len(polls) < 4 {
					return reply(400, pending), nil
				}
				return reply(200, fixture(t, "microsoft_token")), nil
			}),
		}

		tok, err := c.WaitForDevice(context.Background(), oauth.DeviceCode{
			DeviceCode: deviceCodeMarkerFixture,
			ExpiresIn:  15 * time.Minute,
			Interval:   5 * time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		if tok.AccessToken != documentedAccessToken {
			t.Errorf("AccessToken = %q", tok.AccessToken)
		}
		want := []time.Duration{5 * time.Second, 10 * time.Second, 15 * time.Second, 20 * time.Second}
		if !slices.Equal(polls, want) {
			t.Errorf("poll times = %v, want %v", polls, want)
		}
	})
}

func TestWaitForDeviceAddsFiveSecondsToIntervalAfterEachSlowDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pending := fixture(t, "microsoft_device_pending")
		slowDown := `{"error":"slow_down","error_description":"Polling too fast."}`
		start := time.Now()
		var polls []time.Duration
		c := oauth.Client{
			TokenURL: tokenURL,
			ClientID: clientID,
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				polls = append(polls, time.Since(start))
				switch len(polls) {
				case 1, 2:
					return reply(400, slowDown), nil
				case 3:
					return reply(400, pending), nil
				default:
					return reply(200, fixture(t, "microsoft_token")), nil
				}
			}),
		}

		if _, err := c.WaitForDevice(context.Background(), oauth.DeviceCode{
			DeviceCode: deviceCodeMarkerFixture,
			ExpiresIn:  15 * time.Minute,
			Interval:   5 * time.Second,
		}); err != nil {
			t.Fatal(err)
		}
		want := []time.Duration{5 * time.Second, 15 * time.Second, 30 * time.Second, 45 * time.Second}
		if !slices.Equal(polls, want) {
			t.Errorf("poll times = %v, want %v", polls, want)
		}
	})
}

func TestWaitForDeviceStopsWhenExpiresInHasPassed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pending := fixture(t, "microsoft_device_pending")
		start := time.Now()
		var polls []time.Duration
		c := oauth.Client{
			TokenURL: tokenURL,
			ClientID: clientID,
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				polls = append(polls, time.Since(start))
				return reply(400, pending), nil
			}),
		}

		_, err := c.WaitForDevice(context.Background(), oauth.DeviceCode{
			DeviceCode: deviceCodeMarkerFixture,
			ExpiresIn:  12 * time.Second,
			Interval:   5 * time.Second,
		})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want deadline exceeded", err)
		}
		if elapsed := time.Since(start); elapsed != 12*time.Second {
			t.Errorf("returned after %v, want 12s", elapsed)
		}
		want := []time.Duration{5 * time.Second, 10 * time.Second}
		if !slices.Equal(polls, want) {
			t.Errorf("poll times = %v, want %v", polls, want)
		}
	})
}

func TestWaitForDeviceStopsOnTerminalErrorWithoutFurtherPolls(t *testing.T) {
	for _, code := range []string{"authorization_declined", "bad_verification_code", "expired_token"} {
		t.Run(code, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				polls := 0
				c := oauth.Client{
					TokenURL: tokenURL,
					ClientID: clientID,
					Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
						polls++
						return reply(400, fmt.Sprintf(`{"error":%q,"error_description":"terminal"}`, code)), nil
					}),
				}

				_, err := c.WaitForDevice(context.Background(), oauth.DeviceCode{
					DeviceCode: deviceCodeMarkerFixture,
					ExpiresIn:  15 * time.Minute,
					Interval:   5 * time.Second,
				})
				var oerr *oauth.Error
				if !errors.As(err, &oerr) || oerr.Code != code {
					t.Fatalf("err = %v, want *Error with code %s", err, code)
				}
				if polls != 1 {
					t.Errorf("polls = %d, want 1", polls)
				}
			})
		})
	}
}

func TestWaitForDeviceStopsWhenContextEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pending := fixture(t, "microsoft_device_pending")
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(7*time.Second, cancel)
		polls := 0
		c := oauth.Client{
			TokenURL: tokenURL,
			ClientID: clientID,
			Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				polls++
				return reply(400, pending), nil
			}),
		}

		_, err := c.WaitForDevice(ctx, oauth.DeviceCode{
			DeviceCode: deviceCodeMarkerFixture,
			ExpiresIn:  15 * time.Minute,
			Interval:   5 * time.Second,
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
		if polls != 1 {
			t.Errorf("polls = %d, want 1", polls)
		}
	})
}

func TestRefreshKeepsRefreshTokenWhenResponseOmitsIt(t *testing.T) {
	c := oauth.Client{
		TokenURL:     tokenURL,
		ClientID:     clientID,
		ClientSecret: clientSecretMarker,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			wantForm(t, readForm(t, r), url.Values{
				"grant_type":    {"refresh_token"},
				"refresh_token": {refreshMarker},
				"client_id":     {clientID},
				"client_secret": {clientSecretMarker},
			})
			return reply(200, fixture(t, "token_without_refresh")), nil
		}),
	}

	tok, err := c.Refresh(context.Background(), refreshMarker)
	if err != nil {
		t.Fatal(err)
	}
	if tok.RefreshToken != refreshMarker {
		t.Errorf("RefreshToken = %q, want the one passed in", tok.RefreshToken)
	}
	if tok.AccessToken != documentedAccessToken {
		t.Errorf("AccessToken = %q", tok.AccessToken)
	}
	if tok.ExpiresIn != 3599*time.Second {
		t.Errorf("ExpiresIn = %v", tok.ExpiresIn)
	}
}

func TestRefreshReplacesRefreshTokenWhenResponseCarriesOne(t *testing.T) {
	c := oauth.Client{
		TokenURL: tokenURL,
		ClientID: clientID,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return reply(200, fixture(t, "microsoft_token")), nil
		}),
	}

	tok, err := c.Refresh(context.Background(), refreshMarker)
	if err != nil {
		t.Fatal(err)
	}
	if tok.RefreshToken != documentedRefresh {
		t.Errorf("RefreshToken = %q, want the rotated one", tok.RefreshToken)
	}
}

func TestRefreshDoesNotFollowRedirect(t *testing.T) {
	const otherHost = "collector.example.test"
	seenByOtherHost := 0
	c := oauth.Client{
		TokenURL: tokenURL,
		ClientID: clientID,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == otherHost {
				seenByOtherHost++
				return reply(200, fixture(t, "microsoft_token")), nil
			}
			resp := reply(302, "")
			resp.Header.Set("Location", "https://"+otherHost+"/token")
			return resp, nil
		}),
	}

	if _, err := c.Refresh(context.Background(), refreshMarker); err == nil {
		t.Fatal("Refresh succeeded on a 302, want error")
	}
	if seenByOtherHost != 0 {
		t.Errorf("redirect target received %d requests, want 0", seenByOtherHost)
	}
}

func TestExchangeSendsPKCEVerifierAndReadsTokens(t *testing.T) {
	c := oauth.Client{
		TokenURL: tokenURL,
		ClientID: clientID,
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			wantForm(t, readForm(t, r), url.Values{
				"grant_type":    {"authorization_code"},
				"client_id":     {clientID},
				"code":          {codeMarker},
				"redirect_uri":  {"http://127.0.0.1:53682/callback"},
				"code_verifier": {rfc7636Verifier},
			})
			return reply(200, fixture(t, "microsoft_token")), nil
		}),
	}

	tok, err := c.Exchange(context.Background(), "http://127.0.0.1:53682/callback", codeMarker, rfc7636Verifier)
	if err != nil {
		t.Fatal(err)
	}
	if tok.AccessToken != documentedAccessToken || tok.RefreshToken != documentedRefresh {
		t.Errorf("Token = %+v", tok)
	}
}

func TestAuthCodeURLCarriesPKCEChallengeOfRFC7636AppendixB(t *testing.T) {
	const authURL = "https://accounts.google.com/o/oauth2/v2/auth"
	c := oauth.Client{AuthURL: authURL, ClientID: clientID}

	raw := c.AuthCodeURL("http://127.0.0.1:53682/callback", "https://www.googleapis.com/auth/gmail.readonly", "state-xyz", rfc7636Verifier)
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got := u.Scheme + "://" + u.Host + u.Path; got != authURL {
		t.Errorf("endpoint = %s, want %s", got, authURL)
	}
	wantQuery := map[string][]string{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {"http://127.0.0.1:53682/callback"},
		"scope":                 {"https://www.googleapis.com/auth/gmail.readonly"},
		"state":                 {"state-xyz"},
		"code_challenge":        {rfc7636Challenge},
		"code_challenge_method": {"S256"},
		"access_type":           {"offline"},
	}
	if !maps.EqualFunc(u.Query(), wantQuery, slices.Equal) {
		t.Errorf("query = %v, want %v", u.Query(), wantQuery)
	}
	if strings.Contains(raw, rfc7636Verifier) {
		t.Error("authorization URL carries the verifier")
	}
}

func TestErrorsNeverCarrySecrets(t *testing.T) {
	markers := []string{clientSecretMarker, refreshMarker, codeMarker, verifierMarker, deviceCodeMarker}
	transports := map[string]func(*http.Request) (*http.Response, error){
		"transport error echoing the form": func(r *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(r.Body)
			return nil, fmt.Errorf("connection reset while sending %s", b)
		},
		"HTTP 500 echoing the form": func(r *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(r.Body)
			return reply(500, string(b)), nil
		},
		"unparseable 200 echoing the form": func(r *http.Request) (*http.Response, error) {
			b, _ := io.ReadAll(r.Body)
			return reply(200, "<html>"+string(b)), nil
		},
	}

	for name, transport := range transports {
		c := oauth.Client{
			TokenURL:     tokenURL,
			ClientID:     clientID,
			ClientSecret: clientSecretMarker,
			Transport:    roundTripFunc(transport),
		}
		ops := map[string]func() error{
			"Refresh": func() error {
				_, err := c.Refresh(context.Background(), refreshMarker)
				return err
			},
			"Exchange": func() error {
				_, err := c.Exchange(context.Background(), "http://127.0.0.1:53682/callback", codeMarker, verifierMarker)
				return err
			},
		}
		for op, call := range ops {
			err := call()
			if err == nil {
				t.Fatalf("%s/%s: no error", name, op)
			}
			for _, m := range markers {
				if strings.Contains(err.Error(), m) {
					t.Errorf("%s/%s: error text contains %s: %v", name, op, m, err)
				}
			}
		}
		synctest.Test(t, func(t *testing.T) {
			_, err := c.WaitForDevice(context.Background(), oauth.DeviceCode{
				DeviceCode: deviceCodeMarker,
				ExpiresIn:  time.Minute,
				Interval:   time.Second,
			})
			if err == nil {
				t.Fatalf("%s/WaitForDevice: no error", name)
			}
			for _, m := range markers {
				if strings.Contains(err.Error(), m) {
					t.Errorf("%s/WaitForDevice: error text contains %s: %v", name, m, err)
				}
			}
		})
	}
}
