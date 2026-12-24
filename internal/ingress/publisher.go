package ingress

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
)

// PublisherRepository is the id of the repository whose release makes this
// publish, from the "repository" claim of the CI run's token; "" when the
// token names none, as the bootstrap's does. The guard has checked the token
// (Publisher), and the library's Claims leave this claim out.
func PublisherRepository(ctx context.Context) string {
	claims := Publisher(ctx)
	if claims == nil {
		return ""
	}
	parts := strings.Split(claims.Raw, ".")
	if len(parts) != 3 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var body struct {
		Repository string `json:"repository"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return ""
	}
	return body.Repository
}
