package testkit

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/rickdaalhuizen/xot/internal/fetch"
	"github.com/rickdaalhuizen/xot/internal/oauth"
)

const deviceGrant = "urn:ietf:params:oauth:grant-type:device_code"

type Reply struct {
	Status int
	Body   []byte
}

// MicrosoftLogin serves the device-code and token endpoints on loopback. Device-code grants get polls in order, the last one repeated.
func MicrosoftLogin(t *testing.T, device []byte, polls []Reply, refresh Reply) oauth.Client {
	t.Helper()
	var mu sync.Mutex
	next := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/devicecode":
			w.Write(device)
		case "/token":
			if err := r.ParseForm(); err != nil {
				t.Errorf("parse the token form: %v", err)
			}
			reply := refresh
			if r.PostForm.Get("grant_type") == deviceGrant {
				mu.Lock()
				reply = polls[min(next, len(polls)-1)]
				next++
				mu.Unlock()
			}
			status := reply.Status
			if status == 0 {
				t.Errorf("the login endpoint got an unexpected %s grant", r.PostForm.Get("grant_type"))
				status = http.StatusInternalServerError
			}
			w.WriteHeader(status)
			w.Write(reply.Body)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return oauth.Client{
		DeviceURL: srv.URL + "/devicecode",
		TokenURL:  srv.URL + "/token",
		Transport: srv.Client().Transport,
	}
}

// MicrosoftGraph serves graph.microsoft.com on loopback. The certificate names that host, so verification runs on the real name.
func MicrosoftGraph(t *testing.T, handler http.HandlerFunc) fetch.Client {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		DNSNames:     []string{"graph.microsoft.com"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)

	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	return fetch.Client{
		Resolve: func(_ context.Context, host string) ([]netip.Addr, error) {
			if host != "graph.microsoft.com" {
				return nil, fmt.Errorf("testkit: unexpected host %q", host)
			}
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		},
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, srv.Listener.Addr().String())
		},
		RootCAs: pool,
	}
}
