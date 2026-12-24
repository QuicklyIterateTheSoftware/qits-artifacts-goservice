// Package testkit runs the service in a test, with nothing bypassed: a fake
// idp that signs real RS256 tokens, a fresh Postgres schema, a volume in a
// temp directory, and the same gate and guard as in production.
//
// A test package that uses the database calls Main from its TestMain:
//
//	func TestMain(m *testing.M) { testkit.Main(m) }
package testkit

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/pgtest"
)

// Main runs a test binary with the package's embedded Postgres (pgtest),
// stopped after the tests. pgtest needs QITS_DOMAIN and a credential for
// qits-mirror the first time, to fetch the Postgres binaries (README,
// "Building and tests").
func Main(m *testing.M) { os.Exit(pgtest.Run(m)) }

// Domain is the platform domain a test service is configured with.
const Domain = "platform.test"

// The credentials the fake idp knows.
const (
	// GrantClientID and GrantClientSecret are a client pair as maven, npm,
	// go and docker send it. The grant answers a JWT with GrantRoles.
	GrantClientID, GrantClientSecret = "ci-client", "ci-secret"
	// OwnClientID and OwnClientSecret are the service's own idp client, the
	// only one allowed to introspect tokens and sessions.
	OwnClientID, OwnClientSecret = "dev-qits-artifacts-goservice", "secret"
	// LiveToken is the one qits_tok_ value introspection knows.
	LiveToken = "qits_tok_live"
	// LiveSession is the one qits-session cookie value that is a live session.
	LiveSession = "session-live"
)

// The roles of the platform, for Mint.
const (
	RoleAdmin  = "qits:admin"
	RoleAgent  = "qits:agent"
	RoleSystem = "qits:system"
	RoleCIRun  = "qits:ci-run"
)

// Idp is a fake qits-idp: discovery, JWKS, the client-credentials grant,
// token introspection and session introspection. Every credential is judged
// here: there is no bypass.
type Idp struct {
	URL string
	key *rsa.PrivateKey
	// GrantRoles are the roles of the JWT the grant and the token
	// introspection answer; qits:agent unless a test changes it.
	GrantRoles []string
	// Grants, Introspections and Sessions count the calls to those APIs.
	Grants, Introspections, Sessions atomic.Int32
	srv                              *httptest.Server
	ownOnce                          sync.Once
	own                              string
}

// Close stops the fake idp before the test ends: idp out of reach.
func (i *Idp) Close() { i.srv.Close() }

// NewIdp starts a fake idp for the test.
func NewIdp(t testing.TB) *Idp {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	idp := &Idp{key: key, GrantRoles: []string{RoleAgent}}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	idp.srv = srv
	idp.URL = srv.URL + "/idp"
	mux.HandleFunc("GET /idp/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"issuer": idp.URL, "jwks_uri": idp.URL + "/jwks"})
	})
	mux.HandleFunc("GET /idp/jwks", func(w http.ResponseWriter, r *http.Request) {
		e := big.NewInt(int64(key.E)).Bytes()
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": "k1", "use": "sig", "alg": "RS256",
			"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(e),
		}}})
	})
	mux.HandleFunc("POST /idp/token", func(w http.ResponseWriter, r *http.Request) {
		idp.Grants.Add(1)
		id, secret, _ := r.BasicAuth()
		if r.FormValue("grant_type") != "client_credentials" || id != GrantClientID || secret != GrantClientSecret {
			http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": idp.sign(idp.GrantRoles, nil), "token_type": "Bearer", "expires_in": 3600})
	})
	own := func(w http.ResponseWriter, r *http.Request) bool {
		id, secret, _ := r.BasicAuth()
		if id != OwnClientID || secret != OwnClientSecret {
			http.Error(w, "not your API", http.StatusUnauthorized)
			return false
		}
		return true
	}
	mux.HandleFunc("POST /idp/api/tokens/introspect", func(w http.ResponseWriter, r *http.Request) {
		idp.Introspections.Add(1)
		if !own(w, r) {
			return
		}
		var in struct{ Token string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in.Token != LiveToken {
			http.Error(w, `{"error":"not_found"}`, http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"accessToken": idp.sign(idp.GrantRoles, nil), "expiresIn": 3600})
	})
	mux.HandleFunc("POST /idp/api/sessions/introspect", func(w http.ResponseWriter, r *http.Request) {
		idp.Sessions.Add(1)
		if !own(w, r) {
			return
		}
		var in struct{ Token string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in.Token != LiveSession {
			http.Error(w, `{"error":"not_found"}`, http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"userId": "0190a1b2-0000-7000-8000-000000000001", "username": "tester",
			"expiresAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		})
	})
	return idp
}

func (i *Idp) sign(roles []string, extra map[string]any) string {
	c := jwt.MapClaims{
		"iss": i.URL, "aud": auth.Audience, "sub": "test-subject",
		"exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix(), "groups": roles,
	}
	for k, v := range extra {
		c[k] = v
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, c)
	tok.Header["kid"] = "k1"
	s, err := tok.SignedString(i.key)
	if err != nil {
		panic(err)
	}
	return s
}

// Mint returns a bearer with roles and extra claims ("sub", "exp", "aud" and
// "iss" may be overridden to make a token the service must refuse).
func (i *Idp) Mint(t testing.TB, roles []string, claims map[string]any) string {
	t.Helper()
	return i.sign(roles, claims)
}

// CIRun is a CI run's bearer: the only one that may publish.
func (i *Idp) CIRun(t testing.TB) string {
	return i.Mint(t, []string{RoleCIRun}, map[string]any{"sub": "ci-run-1"})
}

// System is a platform service's bearer.
func (i *Idp) System(t testing.TB) string {
	return i.Mint(t, []string{RoleSystem}, map[string]any{"sub": "dev-qits-ci"})
}

// Own is the service's own bearer: what it sends to the Java service. The
// token is the same for the whole test, so a fake Java service can compare.
func (i *Idp) Own(t testing.TB) string {
	t.Helper()
	i.ownOnce.Do(func() { i.own = i.sign([]string{RoleSystem}, map[string]any{"sub": OwnClientID}) })
	return i.own
}

// Admin is an administrator's bearer.
func (i *Idp) Admin(t testing.TB) string {
	return i.Mint(t, []string{RoleAdmin}, map[string]any{"sub": "admin-1"})
}

// Agent is an agent's bearer: it may read and nothing else.
func (i *Idp) Agent(t testing.TB) string {
	return i.Mint(t, []string{RoleAgent}, map[string]any{"sub": "agent-1"})
}

// Basic is the value of an Authorization header for a user and a password.
func Basic(user, password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))
}
