package releaseorigin

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/upstream"
)

// This file is the copy from the Java service. It is temporary: delete it,
// and its one call in route.go, when internal/upstream goes.

const (
	// javaCopyBytes caps the Java answer (it is held in memory). A row is
	// about 300 bytes, so this is room for some 50000 versions of a package.
	javaCopyBytes = 16 << 20
	// javaCopyTimeout is how long a read waits for the Java service.
	javaCopyTimeout = 10 * time.Second
)

// javaList is the Java service's answer to GET /artifacts/api/release-origins.
type javaList struct {
	Origins []struct {
		PackageType               string    `json:"packageType"`
		PackageName               string    `json:"packageName"`
		Version                   string    `json:"version"`
		ReleaseRequestQualifiedID *string   `json:"releaseRequestQualifiedId"`
		RepositoryName            *string   `json:"repositoryName"`
		RecordedAt                time.Time `json:"recordedAt"`
	} `json:"origins"`
}

// copyFromJava stores the origins the Java service has for this read, so
// that the read can then be answered from the local table. It asks when the
// read is for one version with no local row, and for every read of a whole
// list (a list cannot tell which rows it lacks). With the upstream off it
// does nothing.
//
// The Java service gets the same question with the caller's own credential.
// A stored row keeps Java's recordedAt; see the query ReleaseOriginCopy.
//
// It returns nothing on purpose. This is a read for display: when the Java
// service does not answer, or a row cannot be stored, a warning is logged
// and the caller gets the local rows.
func copyFromJava(r *http.Request, d *app.Deps, packageType, packageName, version string) {
	if !d.Upstream.Enabled() {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), javaCopyTimeout)
	defer cancel()
	q := d.Queries()
	query := url.Values{"packageType": {packageType}, "packageName": {packageName}}
	if version != "" {
		_, err := q.ReleaseOriginGet(ctx, store.ReleaseOriginGetParams{
			PackageType: packageType, PackageName: packageName, Version: version})
		if !errors.Is(err, pgx.ErrNoRows) {
			// The row is here, or the database failed: the route's own read
			// reports that.
			return
		}
		query.Set("version", version)
	}
	var got javaList
	err := d.Upstream.GetJSON(ctx, upstream.CallerOf(r), "/artifacts/api/release-origins?"+query.Encode(), javaCopyBytes, &got)
	if err != nil {
		d.Log.Warn("release origins: the Java service gave no answer; answering from the local table",
			"packageType", packageType, "packageName", packageName, "version", version, "error", err)
		return
	}
	for _, o := range got.Origins {
		n, ok := normalise(o.PackageType, o.PackageName, o.Version, deref(o.ReleaseRequestQualifiedID), deref(o.RepositoryName))
		// Only rows that answer the question, and only with a real time.
		if !ok || n.PackageType != packageType || n.PackageName != packageName ||
			(version != "" && n.Version != version) || o.RecordedAt.IsZero() {
			continue
		}
		err := q.ReleaseOriginCopy(ctx, store.ReleaseOriginCopyParams{
			PackageType:               n.PackageType,
			PackageName:               n.PackageName,
			Version:                   n.Version,
			ReleaseRequestQualifiedID: n.ReleaseRequestQualifiedID,
			RepositoryName:            n.RepositoryName,
			RecordedAt:                pgtype.Timestamptz{Time: o.RecordedAt, Valid: true},
		})
		if err != nil {
			d.Log.Warn("release origins: a row of the Java service was not stored",
				"packageType", n.PackageType, "packageName", n.PackageName, "version", n.Version, "error", err)
			return
		}
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
