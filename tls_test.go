package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/testkit"
)

const servedHost = "registry-go.qits." + testkit.Domain

// certificate writes a self-signed pair, as the deployer's two files.
func certificate(t *testing.T) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: servedHost},
		DNSNames: []string{servedHost, "*.qits." + testkit.Domain}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	k, _ := x509.MarshalECPrivateKey(key)
	dir := t.TempDir()
	crt, kf := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	os.WriteFile(crt, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	os.WriteFile(kf, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: k}), 0o600)
	return crt, kf
}

// With the deployer's certificate the service serves TLS beside plain 8080,
// with the same gate on both, and answers 421 for a name it does not serve.
func TestTLSBesidePlain(t *testing.T) {
	idp, _ := environment(t)
	crt, key := certificate(t)
	for k, v := range map[string]string{
		"QITS_TLS_CERT_FILE": crt, "QITS_TLS_KEY_FILE": key,
		"QITS_HTTPS_ADDR": "127.0.0.1:0", "QITS_SERVED_HOSTS": servedHost,
	} {
		t.Setenv(k, v)
	}
	ctx, cancel := context.WithCancel(context.Background())
	addrs := make(chan [2]net.Addr, 1)
	done := make(chan error, 1)
	go func() { done <- run(ctx, func(p, s net.Addr) { addrs <- [2]net.Addr{p, s} }) }()
	var plain, secure string
	select {
	case a := <-addrs:
		if a[1] == nil {
			t.Fatal("no TLS listener although a certificate was given")
		}
		plain, secure = "http://"+a[0].String(), "https://"+a[1].String()
	case err := <-done:
		t.Fatalf("run stopped at start: %v", err)
	}
	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true, ServerName: servedHost}, ForceAttemptHTTP2: true,
	}}
	send := func(url, host, bearer string) *http.Response {
		req, _ := http.NewRequest("GET", url, nil)
		if host != "" {
			req.Host = host
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res
	}
	if res := send(secure+"/artifacts/q/health/ready", servedHost, ""); res.StatusCode != 200 || res.ProtoMajor != 2 {
		t.Errorf("health over TLS: %d %s", res.StatusCode, res.Proto)
	}
	if res := send(secure+"/v2/", servedHost, ""); res.StatusCode != 401 || res.Header.Get("Www-Authenticate") != `Bearer realm="https://`+servedHost+`/token",service="`+servedHost+`"` {
		t.Errorf("/v2/ over TLS: %d %q", res.StatusCode, res.Header.Values("Www-Authenticate"))
	}
	if res := send(secure+"/artifacts/maven/maven/a/b/1/b-1.jar", servedHost, idp.Agent(t)); res.StatusCode != 404 { // the Maven family's 404: nothing is stored
		t.Errorf("a family route over TLS: %d", res.StatusCode)
	}
	if res := send(secure+"/artifacts/q/health/ready", "other.qits."+testkit.Domain, ""); res.StatusCode != http.StatusMisdirectedRequest {
		t.Errorf("a name this service does not serve: %d", res.StatusCode)
	}
	// On 8080 the gate is on as well, and any Host is served.
	if res := send(plain+"/artifacts/api/repositories", "other.qits."+testkit.Domain, ""); res.StatusCode != 401 {
		t.Errorf("8080 without a credential: %d", res.StatusCode)
	}
	if res := send(plain+"/artifacts/api/repositories", "", idp.Agent(t)); res.StatusCode != 200 {
		t.Errorf("8080 with a credential: %d", res.StatusCode)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run ended with %v", err)
		}
	case <-time.After(time.Minute):
		t.Fatal("run did not stop")
	}
}

// QITS_INGRESS_TLS_ENABLED=false keeps the service on 8080 although the
// certificate files are set. The gate stays on.
func TestTLSTurnedOff(t *testing.T) {
	environment(t)
	crt, key := certificate(t)
	t.Setenv("QITS_TLS_CERT_FILE", crt)
	t.Setenv("QITS_TLS_KEY_FILE", key)
	t.Setenv("QITS_INGRESS_TLS_ENABLED", "false")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	addrs := make(chan [2]net.Addr, 1)
	done := make(chan error, 1)
	go func() { done <- run(ctx, func(p, s net.Addr) { addrs <- [2]net.Addr{p, s} }) }()
	select {
	case a := <-addrs:
		if a[1] != nil {
			t.Fatal("a TLS listener although TLS is turned off")
		}
		if res, _ := get(t, "GET", "http://"+a[0].String()+"/artifacts/api/repositories", ""); res.StatusCode != 401 {
			t.Errorf("the gate is off with TLS off: %d", res.StatusCode)
		}
	case err := <-done:
		t.Fatalf("run stopped at start: %v", err)
	}
	cancel()
	<-done
}

// servedHosts passes QITS_SERVED_HOSTS through and temporarily adds mirror.<domain>
// for any registry.<domain> entry so clients targeting mirror.qits.<d> are accepted
// until the alias host retires.
func TestServedHostsAddsMirrorAlias(t *testing.T) {
	t.Setenv("QITS_SERVED_HOSTS", "")
	if got := servedHosts(); got != nil {
		t.Fatalf("empty QITS_SERVED_HOSTS = %v, want nil", got)
	}
	t.Setenv("QITS_SERVED_HOSTS", "registry-go.qits.example")
	if got, want := servedHosts(), []string{"registry-go.qits.example"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("non-registry host = %v, want %v", got, want)
	}
	t.Setenv("QITS_SERVED_HOSTS", " registry.qits.wohlben.eu ")
	if got, want := servedHosts(), []string{"registry.qits.wohlben.eu", "mirror.qits.wohlben.eu"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("registry host = %v, want %v", got, want)
	}
}
