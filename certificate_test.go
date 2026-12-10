package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
	"qits.wohlben.eu/qits-integrations-golib/tlscert"
)

// The certificate in memory (qits-3258): the service starts from the
// deployer's files alone, takes a new certificate from qits-certificates and
// serves it on the next handshake with no restart, and ignores one that
// covers nothing it lacks.

// otherName is a name the service serves that the deployer's certificate
// does not cover.
const otherName = "registry." + testkit.Domain

type pair struct{ chain, key string }

// issue makes a certificate for names that ends after days.
func issue(t *testing.T, serial int64, days int, names ...string) pair {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: names[0]}, DNSNames: names,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Duration(days) * 24 * time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	k, _ := x509.MarshalPKCS8PrivateKey(key)
	return pair{string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: k}))}
}

// fakeCertificates is qits-certificates' API A1. It answers only the
// service's own bearer. While down it drops every connection; while it holds
// nothing it answers 503.
type fakeCertificates struct {
	bearer   string
	mu       sync.Mutex
	down     bool
	current  *pair
	serial   string
	answered int
}

func (f *fakeCertificates) set(down bool, p *pair, serial string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down, f.current, f.serial, f.answered = down, p, serial, 0
}

func (f *fakeCertificates) answers() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.answered
}

func (f *fakeCertificates) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			conn.Close()
		}
		return
	}
	if r.URL.Path != "/certificates/api/public-certificate" || r.Header.Get("Authorization") != "Bearer "+f.bearer {
		http.Error(w, "no", http.StatusForbidden)
		return
	}
	if f.current == nil {
		http.Error(w, "no certificate yet", http.StatusServiceUnavailable)
		return
	}
	f.answered++
	if r.Header.Get("If-None-Match") == `"`+f.serial+`"` {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"kind": "public", "serial": f.serial,
		"certificate": f.current.chain, "chain": f.current.chain, "key": f.current.key})
}

// withCertificates sets the deployer's environment with a certificate for
// servedHost that ends in 60 days, gives the service its own bearer, and
// points the holder at a fake qits-certificates that is down.
func withCertificates(t *testing.T) *fakeCertificates {
	t.Helper()
	idp, _ := environment(t)
	idpURL, _ := ownGrant(t, idp)
	held := issue(t, 1, 60, servedHost, "*.qits."+testkit.Domain)
	dir := t.TempDir()
	crt, key := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	os.WriteFile(crt, []byte(held.chain), 0o600)
	os.WriteFile(key, []byte(held.key), 0o600)
	fake := &fakeCertificates{bearer: idp.Own(t), down: true}
	srv := httptest.NewTLSServer(fake)
	t.Cleanup(srv.Close)
	for k, v := range map[string]string{
		"QITS_RESOURCE_IDP_URL": idpURL,
		"QITS_TLS_CERT_FILE":    crt, "QITS_TLS_KEY_FILE": key,
		"QITS_HTTPS_ADDR":       "127.0.0.1:0",
		"QITS_SERVED_HOSTS":     servedHost + "," + otherName,
		tlscert.EnvURL:          srv.URL + "/certificates/api/public-certificate",
		tlscert.EnvAllowedHosts: srv.URL,
		"QITS_TRUST_ANCHORS":    string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})),
	} {
		t.Setenv(k, v)
	}
	return fake
}

// serveTLS runs the service as main does and returns both addresses. The
// service stops at the end of the test.
func serveTLS(t *testing.T) (plain, secure string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	addrs := make(chan [2]net.Addr, 1)
	done := make(chan error, 1)
	go func() { done <- run(ctx, func(p, s net.Addr) { addrs <- [2]net.Addr{p, s} }) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("run ended with %v", err)
			}
		case <-time.After(time.Minute):
			t.Error("run did not stop")
		}
	})
	select {
	case a := <-addrs:
		if a[1] == nil {
			t.Fatal("no TLS listener although a certificate was given")
		}
		return "http://" + a[0].String(), "https://" + a[1].String()
	case err := <-done:
		t.Fatalf("run stopped at start: %v", err)
	case <-time.After(time.Minute):
		t.Fatal("run did not start")
	}
	return "", ""
}

// servedSerial opens a new connection and returns the serial the TLS
// listener presents.
func servedSerial(t *testing.T, secure string) int64 {
	t.Helper()
	conn, err := tls.Dial("tcp", strings.TrimPrefix(secure, "https://"), &tls.Config{InsecureSkipVerify: true, ServerName: servedHost})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	return conn.ConnectionState().PeerCertificates[0].SerialNumber.Int64()
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
	}
}

func TestANewCertificateIsServedWithoutARestart(t *testing.T) {
	fake := withCertificates(t)
	plain, secure := serveTLS(t)

	// qits-certificates out of reach: the deployer's files are enough, and
	// the service is ready.
	if got := servedSerial(t, secure); got != 1 {
		t.Fatalf("at start: serial %d", got)
	}
	if res, body := get(t, "GET", plain+"/artifacts/q/health/ready", ""); res.StatusCode != 200 || !strings.Contains(body, "public-certificate") {
		t.Errorf("readiness: %d %s", res.StatusCode, body)
	}
	// A certificate that covers a served name the held one lacks is taken,
	// and the next handshake gets it. The holder retries a failed fetch
	// within a second, so no event is needed here.
	wider := issue(t, 3, 90, servedHost, "*.qits."+testkit.Domain, otherName)
	fake.set(false, &wider, "3")
	waitFor(t, "the new certificate on a new handshake", func() bool { return servedSerial(t, secure) == 3 })
	// It acknowledges the swap: one more fetch, answered 304.
	waitFor(t, "the acknowledgement", func() bool { return fake.answers() >= 2 })
}

func TestACoveredCertificateIsIgnored(t *testing.T) {
	fake := withCertificates(t)
	later := issue(t, 2, 90, servedHost, "*.qits."+testkit.Domain)
	fake.set(false, &later, "2")
	_, secure := serveTLS(t)

	waitFor(t, "the fetch at start", func() bool { return fake.answers() >= 1 })
	// It ends later, but covers no served name the held one lacks.
	for range 10 {
		if got := servedSerial(t, secure); got != 1 {
			t.Fatalf("a covered certificate was taken: serial %d", got)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
