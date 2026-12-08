// Package docs holds the API document, served at /artifacts/q/openapi.
package docs

import _ "embed"

// OpenAPI is docs/openapi.yml.
//
//go:embed openapi.yml
var OpenAPI []byte
