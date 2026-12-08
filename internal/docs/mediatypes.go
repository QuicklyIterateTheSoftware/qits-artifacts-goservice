package docs

import "strings"

const defaultMediaType = "application/octet-stream"

// byExtension is the Java service's table (DocsMediaTypes). The type is
// decided once, at publish, and stored with the file.
var byExtension = map[string]string{
	"html": "text/html; charset=utf-8", "htm": "text/html; charset=utf-8",
	"js": "text/javascript; charset=utf-8", "mjs": "text/javascript; charset=utf-8",
	"css":  "text/css; charset=utf-8",
	"json": "application/json", "map": "application/json",
	"txt": "text/plain; charset=utf-8",
	"md":  "text/markdown; charset=utf-8",
	"svg": "image/svg+xml", "png": "image/png", "jpg": "image/jpeg", "jpeg": "image/jpeg",
	"gif": "image/gif", "webp": "image/webp", "ico": "image/x-icon", "avif": "image/avif",
	"woff": "font/woff", "woff2": "font/woff2", "ttf": "font/ttf", "otf": "font/otf",
	"eot":         "application/vnd.ms-fontobject",
	"wasm":        "application/wasm",
	"webmanifest": "application/manifest+json",
	"xml":         "application/xml",
	"pdf":         "application/pdf",
	"mp4":         "video/mp4", "webm": "video/webm",
}

// mediaTypeOf is the content type of a file, by the extension of its last
// path segment in lower case. No extension, a trailing dot or an unknown
// extension is application/octet-stream.
func mediaTypeOf(path string) string {
	file := path[strings.LastIndexByte(path, '/')+1:]
	dot := strings.LastIndexByte(file, '.')
	if dot < 0 || dot == len(file)-1 {
		return defaultMediaType
	}
	if t, ok := byExtension[strings.ToLower(file[dot+1:])]; ok {
		return t
	}
	return defaultMediaType
}
