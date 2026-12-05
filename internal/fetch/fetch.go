package fetch

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

var (
	ErrBlocked     = errors.New("fetch: blocked by the address rules")
	ErrHostBinding = errors.New("fetch: the credential is bound to another host")
)

// Design choices, not measured.
const (
	timeoutSeconds = 15
	maxBodyBytes   = 1 << 20
	maxRedirects   = 5
)

var deniedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/128"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("::ffff:0:0/96"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
	netip.MustParsePrefix("ff00::/8"),
}

type Client struct {
	Resolve func(ctx context.Context, host string) ([]netip.Addr, error)
	Dial    func(ctx context.Context, network, address string) (net.Conn, error)
	RootCAs *x509.CertPool
}

type Request struct {
	Method string
	URL    string
	Header http.Header
	Body   []byte
}

type Response struct {
	Status    int
	Header    http.Header
	Body      []byte
	Truncated bool
	URL       string
}

func (c Client) Do(ctx context.Context, req Request) (Response, error) {
	ctx, cancel := context.WithTimeout(ctx, timeoutSeconds*time.Second)
	defer cancel()
	return c.send(ctx, req)
}

func (c Client) Get(ctx context.Context, rawURL string) (Response, error) {
	ctx, cancel := context.WithTimeout(ctx, timeoutSeconds*time.Second)
	defer cancel()
	current := rawURL
	for redirects := 0; ; redirects++ {
		resp, err := c.send(ctx, Request{Method: http.MethodGet, URL: current})
		if err != nil {
			return Response{}, err
		}
		location := resp.Header.Get("Location")
		if resp.Status < 300 || resp.Status > 399 || location == "" {
			return resp, nil
		}
		if redirects == maxRedirects {
			return Response{}, fmt.Errorf("fetch: more than %d redirects", maxRedirects)
		}
		base, err := url.Parse(resp.URL)
		if err != nil {
			return Response{}, fmt.Errorf("fetch: parse redirect base: %w", err)
		}
		next, err := base.Parse(location)
		if err != nil {
			return Response{}, fmt.Errorf("fetch: parse redirect location: %w", err)
		}
		current = next.String()
	}
}

// DoBearer sends one request with token as a Bearer credential. The token goes only to allowedHost over https.
func (c Client) DoBearer(ctx context.Context, req Request, allowedHost, token string) (Response, error) {
	u, err := url.Parse(req.URL)
	if err != nil {
		return Response{}, fmt.Errorf("fetch: parse URL: %w", err)
	}
	if u.Scheme != "https" || u.Hostname() != allowedHost {
		return Response{}, fmt.Errorf("%w: https://%s", ErrHostBinding, allowedHost)
	}
	header := http.Header{}
	maps.Copy(header, req.Header)
	header.Set("Authorization", "Bearer "+token)
	req.Header = header
	return c.Do(ctx, req)
}

func Text(contentType string, body []byte) string {
	mediaType, _, _ := strings.Cut(contentType, ";")
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	var text string
	switch {
	case mediaType == "application/json" || strings.HasSuffix(mediaType, "+json"):
		text = string(body)
	case mediaType == "text/html" || mediaType == "application/xhtml+xml":
		text = htmlText(body)
	case strings.HasPrefix(mediaType, "text/"):
		text = collapse(appendSpaced(nil, string(body)))
	default:
		return ""
	}
	return truncateRunes(text)
}

// send performs one request to the host and port the rules allow, without following redirects.
func (c Client) send(ctx context.Context, req Request) (Response, error) {
	u, err := url.Parse(req.URL)
	if err != nil {
		return Response{}, fmt.Errorf("fetch: parse URL: %w", err)
	}
	port, err := checkURL(u)
	if err != nil {
		return Response{}, err
	}
	addr, err := c.checkHost(ctx, u.Hostname())
	if err != nil {
		return Response{}, err
	}

	dial := c.Dial
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	pinned := net.JoinHostPort(addr.String(), port)
	// Proxy stays nil so the environment's proxy settings are never read.
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dial(ctx, network, pinned)
		},
		TLSClientConfig:   &tls.Config{RootCAs: c.RootCAs},
		DisableKeepAlives: true,
	}
	defer tr.CloseIdleConnections()
	httpClient := &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	var body io.Reader
	if req.Body != nil {
		body = bytes.NewReader(req.Body)
	}
	httpReq, err := http.NewRequestWithContext(ctx, req.Method, u.String(), body)
	if err != nil {
		return Response{}, fmt.Errorf("fetch: build request: %w", err)
	}
	httpReq.Header = make(http.Header, len(req.Header))
	maps.Copy(httpReq.Header, req.Header)

	httpResp, err := httpClient.Do(httpReq)
	if err != nil {
		return Response{}, fmt.Errorf("fetch: send request: %w", err)
	}
	defer httpResp.Body.Close()
	buf, err := io.ReadAll(io.LimitReader(httpResp.Body, maxBodyBytes+1))
	if err != nil {
		return Response{}, fmt.Errorf("fetch: read body: %w", err)
	}
	truncated := len(buf) > maxBodyBytes
	if truncated {
		buf = buf[:maxBodyBytes]
	}
	return Response{
		Status:    httpResp.StatusCode,
		Header:    httpResp.Header,
		Body:      buf,
		Truncated: truncated,
		URL:       u.String(),
	}, nil
}

// checkURL applies rules 1 and 2 and returns the port to connect to.
func checkURL(u *url.URL) (string, error) {
	defaultPort := "443"
	switch u.Scheme {
	case "http":
		defaultPort = "80"
	case "https":
	default:
		return "", fmt.Errorf("%w: rule 1, scheme %q", ErrBlocked, u.Scheme)
	}
	port := u.Port()
	if port == "" {
		port = defaultPort
	}
	if port != "80" && port != "443" {
		return "", fmt.Errorf("%w: rule 1, port %s", ErrBlocked, port)
	}
	if u.User != nil {
		return "", fmt.Errorf("%w: rule 2, userinfo", ErrBlocked)
	}
	return port, nil
}

// checkHost applies rules 3 and 6 and returns the one address the connection is pinned to.
func (c Client) checkHost(ctx context.Context, host string) (netip.Addr, error) {
	name := strings.ToLower(strings.TrimSuffix(host, "."))
	if name == "localhost" || strings.HasSuffix(name, ".localhost") || name == "metadata.google.internal" {
		return netip.Addr{}, fmt.Errorf("%w: rule 3, name %q", ErrBlocked, host)
	}
	addrs, err := c.lookup(ctx, host)
	if err != nil {
		return netip.Addr{}, err
	}
	for _, a := range addrs {
		if denied(a) {
			return netip.Addr{}, fmt.Errorf("%w: rule 6, address %s", ErrBlocked, a)
		}
	}
	return addrs[0], nil
}

func (c Client) lookup(ctx context.Context, host string) ([]netip.Addr, error) {
	if a, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{a}, nil
	}
	resolve := c.Resolve
	if resolve == nil {
		resolve = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	addrs, err := resolve(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("fetch: resolve %s: %w", host, err)
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("fetch: no address for %s", host)
	}
	return addrs, nil
}

func denied(a netip.Addr) bool {
	if a.Zone() != "" {
		return true
	}
	for _, p := range deniedPrefixes {
		if p.Contains(a) {
			return true
		}
	}
	return false
}
