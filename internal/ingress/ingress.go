// Package ingress is the gate in front of every route: what the Java
// service's qits-ingress-core does, for callers that reach the service
// directly. It is always on. There is no mode without it.
//
// The order, for each request on 443 and on 8080 (TLS and the 421 for a
// host this service does not serve are tlsserve's, in main):
//
//	CORS            a preflight from an admitted origin is answered here
//	ambiguous path  a dot segment or a backslash, in any spelling: 400
//	/v1             404: there is no V1 registry here (NoV1)
//	/token          docker's token realm (auth.DockerRealm)
//	credential      Bearer JWT, Bearer or Basic qits_tok_, Basic oauth2:<JWT>,
//	                Basic client id and secret; all become "Bearer <JWT>"
//	health          /artifacts/q/health and below pass with no credential
//	session         the browser cookie qits-session opens the SessionPaths
//	                and SessionPatterns
//	refusal         401 with a Bearer and a Basic challenge; a browser gets
//	                the login page (302) or a JSON 401 that names it
//
// The checks themselves are qits-integrations-golib's (auth.Normalizer,
// auth.DockerRealm, auth.SessionGate, cors). This package orders them and
// adds what the library leaves to the service: the path rule, which paths a
// session opens, and the answers in the Java service's words.
package ingress

import (
	"bytes"
	"net/http"
	"regexp"
	"strings"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/cors"
)

// HealthPrefix is anonymous: the path itself and everything below it. The
// deployer's probe reads /artifacts/q/health/ready on 8080 with no credential.
const HealthPrefix = "/artifacts/q/health"

// NoV1 is the root of docker's V1 registry API, which this service does not
// speak: 404 for everybody, before the credential check. A client asks
// /v1/_ping once its question to /v2/ failed, and takes a 401 there, the
// gate's answer to any other path, for a V1 registry. skopeo then reports
// "can't talk to a V1 container registry" in place of the real error, and
// does not try again (qits-5117).
const NoV1 = "/v1"

// SessionPaths (and SessionPatterns) are the paths a live browser session opens for a read, with
// no other credential: the API document, swagger-ui, the docs files (an <img>
// in the landing app's docs reader) and the docs pages (that reader's frame and
// what the page in it loads; a frame sends only the cookie). An entry that ends in "/*" also
// covers everything below it. A session gives no identity: a route behind it
// that needs a role still answers 401.
var SessionPaths = []string{
	"/artifacts/q/swagger-ui",
	"/artifacts/q/swagger-ui/*",
	"/artifacts/q/openapi",
	"/artifacts/docs/*",
	"/docs/*",
}

// SessionPatterns are paths a live session opens that a list of prefixes
// cannot name: the newest version of an APK and what it is, so the landing
// app's link gives a signed-in person the app (qits-5197). Each matches the
// whole canonical path. The name grammar is internal/apk's; its tests hold
// the two together. Exactly these two paths per name: not the version path
// beside them, nor anything else of the APK wire. A session still gives no
// identity there: the family admits a session itself (auth.SessionFrom),
// as any signed-in person may read these two paths.
// Only GET and HEAD: matchesPattern opens no other method.
var SessionPatterns = []*regexp.Regexp{
	regexp.MustCompile(`^/artifacts/apk/[a-z0-9][a-z0-9._-]{0,63}/latest(\.json)?$`),
}

// The answers this package writes itself, in the Java service's words.
const (
	ambiguousPath   = "The path holds a dot segment or an escaped slash.\n"
	noV1            = "There is no V1 registry here. The registry API is at /v2/.\n"
	cookieNeedsPage = "A session cookie opens a WebSocket or a write only for a page under the platform domain.\n"
)

// Options say what stands in front of the handler.
type Options struct {
	// Gate checks every credential. Required: Wrap panics without it.
	Gate *auth.Normalizer
	// Sessions checks the browser cookie on SessionPaths. Required.
	Sessions *auth.SessionGate
	// CORS turns on the edge's CORS rules for Domain.
	CORS bool
	// Domain is the platform domain.
	Domain string
}

// Wrap puts the gate in front of h. It panics without a Gate or Sessions: a
// service with no credential check must not start.
func Wrap(h http.Handler, o Options) http.Handler {
	if o.Gate == nil || o.Gate.Validator == nil || o.Sessions == nil {
		panic("ingress: the gate needs a Normalizer with a Validator and a SessionGate; there is no open mode")
	}
	o.Gate.Realm = true
	o.Gate.AnonymousPaths = []string{HealthPrefix}
	o.Gate.HealthPaths = nil
	o.Sessions.Paths = nil // this package decides which paths a session opens
	g := &gate{
		checked: o.Gate.Middleware(h),
		realm:   &auth.DockerRealm{Normalizer: o.Gate},
	}
	// The session gate with a probe behind it: the probe is reached only
	// for a live session, with the session on its context.
	g.session = o.Sessions.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(*probe).admitted = r
	}))
	var out http.Handler = g
	if o.CORS {
		out = cors.Middleware(o.Domain)(out)
	}
	return out
}

type gate struct {
	checked http.Handler // the Normalizer, then the service
	session http.Handler // the SessionGate, then the probe
	realm   http.Handler
}

func (g *gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if Ambiguous(r.URL.EscapedPath()) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(ambiguousPath))
		return
	}
	if r.URL.Path == NoV1 || strings.HasPrefix(r.URL.Path, NoV1+"/") {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(noV1))
		return
	}
	if r.URL.Path == auth.TokenPath && (r.Method == http.MethodGet || r.Method == http.MethodPost) {
		g.realm.ServeHTTP(w, r)
		return
	}
	if carriesCredential(r) || matches(r, []string{HealthPrefix, HealthPrefix + "/*"}) {
		g.checked.ServeHTTP(w, r)
		return
	}
	onSessionPath := matches(r, SessionPaths) || matchesPattern(r, SessionPatterns)
	_, cookieErr := r.Cookie(auth.DefaultSessionCookie)
	if onSessionPath && cookieErr == nil {
		p := &probe{header: http.Header{}}
		g.session.ServeHTTP(p, r)
		switch {
		case p.admitted != nil:
			// A live session: on to the service, which sees no identity.
			g.checked.ServeHTTP(w, p.admitted)
		case p.status == http.StatusForbidden:
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(cookieNeedsPage))
		case isBrowser(r):
			p.replay(w)
		default:
			g.checked.ServeHTTP(w, r) // the gate's 401
		}
		return
	}
	if isBrowser(r) {
		// A browser must not meet a Basic challenge, which opens its own
		// credential dialog: the login page, or a 401 that names it.
		p := &probe{header: http.Header{}}
		g.session.ServeHTTP(p, withoutCookie(r))
		p.replay(w)
		return
	}
	g.checked.ServeHTTP(w, r) // no credential: the gate's 401
}

// probe records what the session gate answers, so this package can decide
// what the caller gets.
type probe struct {
	header   http.Header
	status   int
	body     bytes.Buffer
	admitted *http.Request
}

func (p *probe) Header() http.Header { return p.header }

func (p *probe) WriteHeader(code int) {
	if p.status == 0 {
		p.status = code
	}
}

func (p *probe) Write(b []byte) (int, error) {
	if p.status == 0 {
		p.status = http.StatusOK
	}
	return p.body.Write(b)
}

// replay sends the session gate's refusal on: the 302 to the login page, or
// the JSON 401 {"error","login"}. Without its Bearer challenge: the Java
// service sends none on these two.
func (p *probe) replay(w http.ResponseWriter) {
	for name, values := range p.header {
		if name == "Www-Authenticate" {
			continue
		}
		w.Header()[name] = values
	}
	w.WriteHeader(p.status)
	_, _ = w.Write(p.body.Bytes())
}

func withoutCookie(r *http.Request) *http.Request {
	c := r.Clone(r.Context())
	c.Header.Del("Cookie")
	return c
}

func carriesCredential(r *http.Request) bool {
	l := strings.ToLower(r.Header.Get("Authorization"))
	return strings.HasPrefix(l, "bearer ") || strings.HasPrefix(l, "basic ")
}

// isBrowser: the request has Sec-Fetch-Mode, or is a GET that accepts
// text/html.
func isBrowser(r *http.Request) bool {
	if r.Header.Get("Sec-Fetch-Mode") != "" {
		return true
	}
	return r.Method == http.MethodGet && strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html")
}

// matches reports whether the request's path is one of entries. Only a path
// in its canonical spelling matches: no escape of a character that needs
// none, no "//", no dot segment.
func matches(r *http.Request, entries []string) bool {
	p := r.URL.EscapedPath()
	if !canonical(p) {
		return false
	}
	for _, e := range entries {
		if base, ok := strings.CutSuffix(e, "/*"); ok {
			if p == base || strings.HasPrefix(p, base+"/") {
				return true
			}
		} else if p == e {
			return true
		}
	}
	return false
}

// matchesPattern reports whether the request's canonical path matches one of
// patterns.
func matchesPattern(r *http.Request, patterns []*regexp.Regexp) bool {
	// A pattern opens a read alone (qits-5197): a write with the cookie, even from a platform
	// page, never reaches the session gate there.
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return false
	}
	p := r.URL.EscapedPath()
	if !canonical(p) {
		return false
	}
	for _, re := range patterns {
		if re.MatchString(p) {
			return true
		}
	}
	return false
}

func canonical(raw string) bool {
	if !strings.HasPrefix(raw, "/") || strings.Contains(raw, "//") || strings.Contains(raw, `\`) {
		return false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] != '%' {
			continue
		}
		if i+2 >= len(raw) {
			return false
		}
		hi, lo := unhex(raw[i+1]), unhex(raw[i+2])
		if hi < 0 || lo < 0 {
			return false
		}
		c := byte(hi*16 + lo)
		if unreserved(c) || c == '/' || c == '\\' {
			return false
		}
		i += 2
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

func unhex(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}

func unreserved(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_' || c == '~'
}

// Ambiguous reports whether a raw (escaped) path could be read as another
// path further in. It is true for:
//
//   - a "." or ".." segment, also written %2e, and also when an escaped
//     slash %2f makes it (a%2f..%2fb);
//   - a backslash, also written %5c;
//   - an escaped slash that makes an empty segment (a%2f, %2fa, a%2f%2fb).
//
// Any other escaped slash passes. The Java service takes a name or a file
// path with %2f on its npm, docs, sbom, content-hash and API routes
// (@scope%2fname, %40qits%2Fui, alpha%2Ffirst-story%2Fuser-story.md), and
// pact-js sends them so. The Java gate is stricter: it lets only
// @scope%2fname pass.
//
// This stays sound because a path with %2f is never canonical: it matches
// no anonymous path and no session path, so it always meets the credential
// check. A family builds its volume path with blobfs.Join, which refuses a
// slash inside a segment.
func Ambiguous(raw string) bool {
	lower := strings.ToLower(raw)
	if strings.Contains(lower, "%5c") || strings.Contains(raw, `\`) {
		return true
	}
	for _, seg := range strings.Split(lower, "/") {
		if !strings.Contains(seg, "%2") {
			if seg == "." || seg == ".." {
				return true
			}
			continue
		}
		parts := strings.Split(seg, "%2f")
		for _, part := range parts {
			dots := strings.ReplaceAll(part, "%2e", ".")
			if dots == "." || dots == ".." || (part == "" && len(parts) > 1) {
				return true
			}
		}
	}
	return false
}
