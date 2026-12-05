package fetch_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rickdaalhuizen/xot/internal/fetch"
)

var (
	publicA  = netip.MustParseAddr("203.0.113.10")
	publicB  = netip.MustParseAddr("203.0.113.11")
	privateA = netip.MustParseAddr("10.0.0.5")
)

type dialer struct {
	mu     sync.Mutex
	routes map[string]string
	asked  []string
}

// dial records the address the client asked for and connects to the test server routed for it.
func (d *dialer) dial(ctx context.Context, network, address string) (net.Conn, error) {
	d.mu.Lock()
	d.asked = append(d.asked, address)
	target, ok := d.routes[address]
	d.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("test: no route for %s", address)
	}
	var nd net.Dialer
	return nd.DialContext(ctx, network, target)
}

func (d *dialer) askedAddresses() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.asked...)
}

type hits struct {
	mu    sync.Mutex
	hosts []string
	auths []string
}

func (h *hits) record(r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.hosts = append(h.hosts, r.Host)
	h.auths = append(h.auths, r.Header.Get("Authorization"))
}

func (h *hits) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.hosts)
}

func newClient(hosts map[string][]netip.Addr, d *dialer) fetch.Client {
	return fetch.Client{
		Resolve: func(_ context.Context, host string) ([]netip.Addr, error) {
			addrs, ok := hosts[host]
			if !ok {
				return nil, fmt.Errorf("test: unknown host %q", host)
			}
			return addrs, nil
		},
		Dial: d.dial,
	}
}

func literalURL(addr string) string {
	return "http://" + net.JoinHostPort(addr, "80")
}

func TestDoRefusesAnAddressInADenyRange(t *testing.T) {
	for _, tc := range []struct{ rng, addr string }{
		{"0.0.0.0/8", "0.1.2.3"},
		{"10.0.0.0/8", "10.0.0.5"},
		{"100.64.0.0/10", "100.64.0.1"},
		{"127.0.0.0/8", "127.0.0.1"},
		{"169.254.0.0/16", "169.254.169.254"},
		{"172.16.0.0/12", "172.16.0.1"},
		{"192.168.0.0/16", "192.168.1.1"},
		{"224.0.0.0/4", "224.0.0.1"},
		{"240.0.0.0/4", "240.0.0.1"},
		{"::/128", "::"},
		{"::1/128", "::1"},
		{"::ffff:0:0/96", "::ffff:8.8.8.8"},
		{"64:ff9b::/96", "64:ff9b::808:808"},
		{"64:ff9b:1::/48", "64:ff9b:1::1"},
		{"fc00::/7", "fd00:ec2::254"},
		{"fe80::/10", "fe80::1"},
		{"ff00::/8", "ff02::1"},
	} {
		t.Run(tc.rng+" "+tc.addr, func(t *testing.T) {
			d := &dialer{}
			_, err := newClient(nil, d).Do(context.Background(), fetch.Request{Method: http.MethodGet, URL: literalURL(tc.addr)})
			if !errors.Is(err, fetch.ErrBlocked) {
				t.Fatalf("Do() error = %v, want ErrBlocked", err)
			}
			if got := d.askedAddresses(); len(got) != 0 {
				t.Fatalf("dialed %v, want no connection", got)
			}
		})
	}
}

func TestDoAllowsAPublicAddressAtTheEdgeOfADenyRange(t *testing.T) {
	for _, addr := range []string{
		"172.15.255.255",
		"172.32.0.1",
		"100.63.255.255",
		"100.128.0.1",
		"169.253.255.255",
		"11.0.0.1",
		"223.255.255.255",
		"64:ff9b:2::1",
	} {
		t.Run(addr, func(t *testing.T) {
			d := &dialer{}
			_, err := newClient(nil, d).Do(context.Background(), fetch.Request{Method: http.MethodGet, URL: literalURL(addr)})
			if errors.Is(err, fetch.ErrBlocked) {
				t.Fatalf("Do() refused public address %s: %v", addr, err)
			}
			if want := []string{net.JoinHostPort(addr, "80")}; fmt.Sprint(d.askedAddresses()) != fmt.Sprint(want) {
				t.Fatalf("dialed %v, want %v", d.askedAddresses(), want)
			}
		})
	}
}

func TestDoRefusesANameThatResolvesToAPrivateAddressAlongsideAPublicOne(t *testing.T) {
	hosts := map[string][]netip.Addr{"mixed.example": {publicA, privateA}}
	d := &dialer{}
	_, err := newClient(hosts, d).Do(context.Background(), fetch.Request{Method: http.MethodGet, URL: "http://mixed.example/"})
	if !errors.Is(err, fetch.ErrBlocked) {
		t.Fatalf("Do() error = %v, want ErrBlocked", err)
	}
	if got := d.askedAddresses(); len(got) != 0 {
		t.Fatalf("dialed %v, want no connection", got)
	}
}

func TestDoDialsTheCheckedAddressAndSendsTheOriginalHost(t *testing.T) {
	var server hits
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		server.record(r)
	}))
	t.Cleanup(srv.Close)
	d := &dialer{routes: map[string]string{net.JoinHostPort(publicA.String(), "80"): srv.Listener.Addr().String()}}
	hosts := map[string][]netip.Addr{"public.example": {publicA}}
	resp, err := newClient(hosts, d).Do(context.Background(), fetch.Request{Method: http.MethodGet, URL: "http://public.example/"})
	if err != nil {
		t.Fatalf("Do() error = %v", err)
	}
	if resp.Status != http.StatusOK {
		t.Fatalf("Status = %d, want 200", resp.Status)
	}
	if want := "203.0.113.10:80"; fmt.Sprint(d.askedAddresses()) != fmt.Sprint([]string{want}) {
		t.Fatalf("dialed %v, want [%s]", d.askedAddresses(), want)
	}
	if got := server.hosts; len(got) != 1 || got[0] != "public.example" {
		t.Fatalf("server saw Host %v, want [public.example]", got)
	}
}

func TestDoReturnsARedirectAndSendsTheCallerHeaderOnlyToTheFirstHost(t *testing.T) {
	var first, second hits
	firstSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		first.record(r)
		w.Header().Set("Location", "http://second.example/landing")
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(firstSrv.Close)
	secondSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		second.record(r)
	}))
	t.Cleanup(secondSrv.Close)
	d := &dialer{routes: map[string]string{
		"203.0.113.10:80": firstSrv.Listener.Addr().String(),
		"203.0.113.11:80": secondSrv.Listener.Addr().String(),
	}}
	hosts := map[string][]netip.Addr{"first.example": {publicA}, "second.example": {publicB}}
	resp, err := newClient(hosts, d).Do(context.Background(), fetch.Request{
		Method: http.MethodGet,
		URL:    "http://first.example/",
		Header: http.Header{"Authorization": {"Bearer test-token"}},
	})
	if err != nil {
		t.Fatalf("Do() error = %v", err)
	}
	if resp.Status != http.StatusFound {
		t.Fatalf("Status = %d, want 302", resp.Status)
	}
	if got := first.auths; len(got) != 1 || got[0] != "Bearer test-token" {
		t.Fatalf("first host saw Authorization %v, want the caller header", got)
	}
	if n := second.count(); n != 0 {
		t.Fatalf("redirect target received %d requests, want 0", n)
	}
}

func TestGetFollowsAPublicToPublicRedirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host == "start.example" {
			w.Header().Set("Location", "http://next.example/done")
			w.WriteHeader(http.StatusFound)
			return
		}
		io.WriteString(w, "done")
	}))
	t.Cleanup(srv.Close)
	d := &dialer{routes: map[string]string{
		"203.0.113.10:80": srv.Listener.Addr().String(),
		"203.0.113.11:80": srv.Listener.Addr().String(),
	}}
	hosts := map[string][]netip.Addr{"start.example": {publicA}, "next.example": {publicB}}
	resp, err := newClient(hosts, d).Get(context.Background(), "http://start.example/")
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}
	if string(resp.Body) != "done" || resp.URL != "http://next.example/done" {
		t.Fatalf("Get() = body %q url %q, want body %q url %q", resp.Body, resp.URL, "done", "http://next.example/done")
	}
}

func TestGetRefusesARedirectHopThatBreaksTheRules(t *testing.T) {
	for _, tc := range []struct{ name, location string }{
		{"a hop to a loopback IP literal", "http://127.0.0.1/"},
		{"a hop to a name that resolves to 10.0.0.5", "http://private.example/"},
		{"a hop to an ftp URL", "ftp://start.example/file"},
		{"a hop to port 8080", "http://start.example:8080/"},
		{"a hop with userinfo", "http://user:secret@start.example/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", tc.location)
				w.WriteHeader(http.StatusFound)
			}))
			t.Cleanup(srv.Close)
			d := &dialer{routes: map[string]string{"203.0.113.10:80": srv.Listener.Addr().String()}}
			hosts := map[string][]netip.Addr{
				"start.example":   {publicA},
				"private.example": {privateA},
			}
			_, err := newClient(hosts, d).Get(context.Background(), "http://start.example/")
			if !errors.Is(err, fetch.ErrBlocked) {
				t.Fatalf("Get() error = %v, want ErrBlocked", err)
			}
			if want := []string{net.JoinHostPort("203.0.113.10", "80")}; fmt.Sprint(d.askedAddresses()) != fmt.Sprint(want) {
				t.Fatalf("dialed %v, want only the first hop %v", d.askedAddresses(), want)
			}
		})
	}
}

func TestGetStopsAfterFiveRedirects(t *testing.T) {
	var hops atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hops.Add(1)
		w.Header().Set("Location", "http://loop.example/")
		w.WriteHeader(http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	d := &dialer{routes: map[string]string{"203.0.113.10:80": srv.Listener.Addr().String()}}
	hosts := map[string][]netip.Addr{"loop.example": {publicA}}
	_, err := newClient(hosts, d).Get(context.Background(), "http://loop.example/")
	if err == nil || errors.Is(err, fetch.ErrBlocked) {
		t.Fatalf("Get() error = %v, want a redirect-limit error", err)
	}
	if n := hops.Load(); n != 6 {
		t.Fatalf("server saw %d requests, want 6 (the first request and five redirects)", n)
	}
}

func TestDoVerifiesTheCertificateForTheOriginalHostName(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "secure")
	}))
	t.Cleanup(srv.Close)
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	d := &dialer{routes: map[string]string{
		"203.0.113.10:443": srv.Listener.Addr().String(),
		"203.0.113.11:443": srv.Listener.Addr().String(),
	}}
	hosts := map[string][]netip.Addr{"example.com": {publicA}, "other.example": {publicB}}
	c := newClient(hosts, d)
	c.RootCAs = pool

	resp, err := c.Do(context.Background(), fetch.Request{Method: http.MethodGet, URL: "https://example.com/"})
	if err != nil {
		t.Fatalf("Do() error = %v", err)
	}
	if string(resp.Body) != "secure" {
		t.Fatalf("Body = %q, want %q", resp.Body, "secure")
	}

	_, err = c.Do(context.Background(), fetch.Request{Method: http.MethodGet, URL: "https://other.example/"})
	var hostErr x509.HostnameError
	if !errors.As(err, &hostErr) {
		t.Fatalf("Do() error = %v, want a certificate hostname error", err)
	}
}

func TestDoTruncatesABodyAtOneMiBAndSetsTruncated(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(bytes.Repeat([]byte("a"), 2<<20))
	}))
	t.Cleanup(srv.Close)
	d := &dialer{routes: map[string]string{"203.0.113.10:80": srv.Listener.Addr().String()}}
	hosts := map[string][]netip.Addr{"big.example": {publicA}}
	resp, err := newClient(hosts, d).Do(context.Background(), fetch.Request{Method: http.MethodGet, URL: "http://big.example/"})
	if err != nil {
		t.Fatalf("Do() error = %v", err)
	}
	if len(resp.Body) != 1<<20 || !resp.Truncated {
		t.Fatalf("got %d bytes truncated=%v, want 1048576 bytes and Truncated", len(resp.Body), resp.Truncated)
	}
}

func TestDoDoesNotSetTruncatedForABodyOfExactlyOneMiB(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(bytes.Repeat([]byte("a"), 1<<20))
	}))
	t.Cleanup(srv.Close)
	d := &dialer{routes: map[string]string{"203.0.113.10:80": srv.Listener.Addr().String()}}
	hosts := map[string][]netip.Addr{"exact.example": {publicA}}
	resp, err := newClient(hosts, d).Do(context.Background(), fetch.Request{Method: http.MethodGet, URL: "http://exact.example/"})
	if err != nil {
		t.Fatalf("Do() error = %v", err)
	}
	if len(resp.Body) != 1<<20 || resp.Truncated {
		t.Fatalf("got %d bytes truncated=%v, want 1048576 bytes and not Truncated", len(resp.Body), resp.Truncated)
	}
}

func TestDoTruncatesAGzipBodyThatInflatesPastTheCap(t *testing.T) {
	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	zw.Write(make([]byte, 2<<20))
	zw.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Write(compressed.Bytes())
	}))
	t.Cleanup(srv.Close)
	d := &dialer{routes: map[string]string{"203.0.113.10:80": srv.Listener.Addr().String()}}
	hosts := map[string][]netip.Addr{"zip.example": {publicA}}
	resp, err := newClient(hosts, d).Do(context.Background(), fetch.Request{Method: http.MethodGet, URL: "http://zip.example/"})
	if err != nil {
		t.Fatalf("Do() error = %v", err)
	}
	if len(resp.Body) != 1<<20 || !resp.Truncated {
		t.Fatalf("got %d bytes truncated=%v, want 1048576 bytes and Truncated", len(resp.Body), resp.Truncated)
	}
}

func TestDoStopsWhenTheCallerContextExpires(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	d := &dialer{routes: map[string]string{"203.0.113.10:80": srv.Listener.Addr().String()}}
	hosts := map[string][]netip.Addr{"slow.example": {publicA}}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := newClient(hosts, d).Do(ctx, fetch.Request{Method: http.MethodGet, URL: "http://slow.example/"})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Do() error = %v, want context.DeadlineExceeded", err)
	}
}

func TestDoIgnoresTheProxyFromTheEnvironment(t *testing.T) {
	var proxyHits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(proxy.Close)
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("http_proxy", proxy.URL)

	var target hits
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target.record(r)
	}))
	t.Cleanup(srv.Close)
	d := &dialer{routes: map[string]string{"203.0.113.10:80": srv.Listener.Addr().String()}}
	hosts := map[string][]netip.Addr{"public.example": {publicA}}
	resp, err := newClient(hosts, d).Do(context.Background(), fetch.Request{Method: http.MethodGet, URL: "http://public.example/"})
	if err != nil {
		t.Fatalf("Do() error = %v", err)
	}
	if resp.Status != http.StatusOK {
		t.Fatalf("Status = %d, want 200 from the target", resp.Status)
	}
	if n := proxyHits.Load(); n != 0 {
		t.Fatalf("proxy received %d requests, want 0", n)
	}
	if n := target.count(); n != 1 {
		t.Fatalf("target received %d requests, want 1", n)
	}
}
