package ingress

import (
	"net/http"
	"strings"
)

// RegistryTokenPath is the Java service's own token endpoint. docker does
// not use it: the gate's 401 names /token as the realm.
const RegistryTokenPath = "/artifacts/token"

// RegistryToken answers GET and POST /artifacts/token.
//
// In the Java service this endpoint takes a Basic client id and secret and
// relays them to the idp. Behind the gate it never sees one: the gate turns
// every accepted Basic credential into a Bearer before the route, and the
// endpoint does not take a Bearer. So what a caller can get here is its 401
// with a Basic challenge, and that is all this handler answers. Its body has
// no "detail" key, unlike the gate's.
func RegistryToken() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="`+Authority(r.Host)+`"`)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"errors":[{"code":"UNAUTHORIZED","message":"client credentials required"}]}`))
	})
}

// Authority keeps only host-name characters of a Host header, so a caller
// cannot write its own realm into a challenge.
func Authority(host string) string {
	var b strings.Builder
	for _, c := range host {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '-' || c == ':' {
			b.WriteRune(c)
		}
	}
	return b.String()
}
