package releaseorigin

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// Register registers the read route.
func Register(mux app.Mux, d *app.Deps) {
	mux.Handle("GET /artifacts/api/release-origins", d.Read(list(d)))
}

// summary is one origin in the answer. The key order is the Java service's.
// The two origin fields are written as null when absent.
type summary struct {
	PackageType               string  `json:"packageType"`
	PackageName               string  `json:"packageName"`
	Version                   string  `json:"version"`
	ReleaseRequestQualifiedID *string `json:"releaseRequestQualifiedId"`
	RepositoryName            *string `json:"repositoryName"`
	RecordedAt                string  `json:"recordedAt"`
}

type listResponse struct {
	Origins []summary `json:"origins"`
}

// list answers every recorded version of one package, the newest recording
// first, or only the version asked for. Nothing recorded is an empty list,
// never a 404.
func list(d *app.Deps) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		packageType := strings.ToLower(strip(q.Get("packageType")))
		packageName := strip(q.Get("packageName"))
		if packageType == "" || packageName == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"message": "packageType and packageName are required"})
			return
		}
		// A blank version is no version: the whole list.
		version := strip(q.Get("version"))

		// Temporary, for the migration: rows the Java service has and this
		// service does not. Delete this line and javacopy.go with the upstream.
		copyFromJava(r, d, packageType, packageName, version)

		ctx := r.Context()
		var rows []store.ReleaseOrigin
		var err error
		if version != "" {
			var row store.ReleaseOrigin
			row, err = d.Queries().ReleaseOriginGet(ctx, store.ReleaseOriginGetParams{
				PackageType: packageType, PackageName: packageName, Version: version})
			switch {
			case errors.Is(err, pgx.ErrNoRows):
				err = nil
			case err == nil:
				rows = []store.ReleaseOrigin{row}
			}
		} else {
			rows, err = d.Queries().ReleaseOriginList(ctx, store.ReleaseOriginListParams{
				PackageType: packageType, PackageName: packageName})
		}
		if err != nil {
			d.Fail(w, "list release origins", err)
			return
		}
		out := listResponse{Origins: make([]summary, 0, len(rows))}
		for _, row := range rows {
			out.Origins = append(out.Origins, summary{
				PackageType:               row.PackageType,
				PackageName:               row.PackageName,
				Version:                   row.Version,
				ReleaseRequestQualifiedID: row.ReleaseRequestQualifiedID,
				RepositoryName:            row.RepositoryName,
				RecordedAt:                httpkit.Instant(row.RecordedAt.Time),
			})
		}
		writeJSON(w, http.StatusOK, out)
	})
}

// writeJSON writes v as the Java service writes this route's bodies: compact,
// no newline at the end, "<", ">" and "&" not escaped, and the Content-Type
// that Quarkus sends.
func writeJSON(w http.ResponseWriter, status int, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	raw := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	w.Header().Set("Content-Type", "application/json;charset=UTF-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}
