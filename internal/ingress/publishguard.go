package ingress

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"

	"qits.wohlben.eu/qits-integrations-golib/auth"
)

// RoleCIRun is the only role that publishes.
const RoleCIRun = "qits:ci-run"

// Refusal writes one refused publish in a family's own body shape. The
// guard has already set "Connection: close" and, for a challenge, the
// WWW-Authenticate header; Refusal sets the content type and writes status
// and body.
type Refusal func(w http.ResponseWriter, r *http.Request, status int, message string)

// Surface is one family's publish surface: every request under Prefix with
// one of Methods is a publish, also one that matches no route.
type Surface struct {
	// Prefix is matched with strings.HasPrefix on the path: "/artifacts/maven/".
	Prefix string
	// Methods that publish: PUT for most; POST, PATCH and PUT under /v2/.
	Methods []string
	// Refuse is the family's body shape. RefusePlain when nil.
	Refuse Refusal
	// Challenge, when set, gives the WWW-Authenticate value for a publish
	// that carried no credential (only /v2/ has one).
	Challenge func(r *http.Request) string
}

// PublishGuard lets only a CI run publish on the wire surfaces: the bearer
// must be a valid token that holds qits:ci-run. qits:system and qits:admin
// are refused. It looks at method, path prefix and roles only: no claim, no
// coordinate, no header. It runs after the gate and before the routes, so a
// refused publish stores nothing.
//
// A family claims its surface in its Register (d.Guard.Claim). The guard is
// not one of the routes: the server wraps the whole mux in it.
type PublishGuard struct {
	// Validator checks the bearer when the gate has not left its claims.
	Validator *auth.Validator
	Log       *slog.Logger

	surfaces []Surface
}

// Claim adds a surface. Call it while routes are registered, before the
// server starts.
func (g *PublishGuard) Claim(s Surface) {
	if s.Refuse == nil {
		s.Refuse = RefusePlain
	}
	g.surfaces = append(g.surfaces, s)
}

// Surfaces returns what was claimed, for tests.
func (g *PublishGuard) Surfaces() []Surface { return append([]Surface(nil), g.surfaces...) }

// The sentences of the Java service's PublishGuard.
const (
	msgBasic        = "a publish takes a CI run's bearer token, not a Basic credential"
	msgNoCredential = "only a CI run publishes; this publish carried no credential"
	msgInvalid      = "the bearer token is not valid here"
)

var jwtShaped = regexp.MustCompile(`^[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$`)

type publisherKey struct{}

// Publisher returns the claims of the CI run whose publish the guard
// accepted, or nil on a request that is not a publish.
func Publisher(ctx context.Context) *auth.Claims {
	c, _ := ctx.Value(publisherKey{}).(*auth.Claims)
	return c
}

// Middleware judges every publish and passes everything else untouched.
func (g *PublishGuard) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s, ok := g.surface(r)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		refuse := func(status int, message string) {
			g.log().Warn("Refused "+r.Method+" "+r.URL.Path, "status", status, "reason", message)
			w.Header().Set("Connection", "close")
			s.Refuse(w, r, status, message)
		}
		header := r.Header.Get("Authorization")
		if strings.HasPrefix(strings.ToLower(header), "basic ") {
			refuse(http.StatusUnauthorized, msgBasic)
			return
		}
		scheme, token, _ := strings.Cut(header, " ")
		token = strings.TrimSpace(token)
		if !strings.EqualFold(scheme, "bearer") || !jwtShaped.MatchString(token) {
			if s.Challenge != nil {
				w.Header().Set("WWW-Authenticate", s.Challenge(r))
			}
			refuse(http.StatusUnauthorized, msgNoCredential)
			return
		}
		// The gate has checked this bearer already and left its claims;
		// without them (a handler tested on its own) it is checked here.
		claims := auth.ClaimsFrom(r.Context())
		if claims == nil || claims.Raw != token {
			var err error
			claims, err = g.Validator.Validate(r.Context(), token)
			switch {
			case errors.Is(err, auth.ErrUnauthenticated):
				refuse(http.StatusUnauthorized, msgInvalid)
				return
			case err != nil:
				g.log().Warn("a publish could not be checked: the idp is out of reach", "path", r.URL.Path, "error", err)
				w.Header().Set("Connection", "close")
				w.Header().Set("Retry-After", "5")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"message":"the token issuer is unreachable, and this request was not authenticated; retry"}`))
				return
			}
		}
		if !claims.HasRole(RoleCIRun) {
			refuse(http.StatusForbidden, "only a CI run publishes; "+claims.Subject+" holds ["+strings.Join(claims.Groups, ", ")+"]")
			return
		}
		g.log().Info("Accepted "+r.Method+" "+r.URL.Path, "surface", s.Prefix, "publisher", claims.Subject)
		ctx := context.WithValue(auth.WithClaims(r.Context(), claims), publisherKey{}, claims)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (g *PublishGuard) surface(r *http.Request) (Surface, bool) {
	for _, s := range g.surfaces {
		if !strings.HasPrefix(r.URL.Path, s.Prefix) {
			continue
		}
		for _, m := range s.Methods {
			if m == r.Method {
				return s, true
			}
		}
		return Surface{}, false // the first prefix that matches decides
	}
	return Surface{}, false
}

func (g *PublishGuard) log() *slog.Logger {
	if g.Log != nil {
		return g.Log
	}
	return slog.Default()
}

// RefusePlain is the shape of maven, go, daemons, docs and sboms: plain
// text, the sentence and a newline.
func RefusePlain(w http.ResponseWriter, _ *http.Request, status int, message string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(message + "\n"))
}
