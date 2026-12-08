// Package oci is the OCI registry: /v2/... (java-surface.md, Part 13;
// spike-distribution.md).
//
// The wire protocol is CNCF distribution's (handlers.App, embedded). This
// package puts the platform's rules in front of it and keeps the metadata.
// One request passes, in this order:
//
//	the gate and the publish guard   internal/ingress: a valid credential;
//	                                 only qits:ci-run may POST, PATCH or PUT
//	front (http.go)                  the route, the repository row, the
//	                                 answers that differ from distribution's
//	caps and timeouts (upload.go)    1G per layer, 4M per manifest, idle timeout
//	push watcher (manifest.go)       a stored manifest gets its rows
//	copy on read (copyonread.go)     a miss is fetched from the Java service
//	store lock (lock.go)             a manifest PUT waits for a running sweep
//	handlers.App                     distribution
//
// # The volume
//
// Everything is under /data/oci, in distribution's own layout:
//
//	oci/qits-upload-secret                                             signs upload sessions
//	oci/docker/registry/v2/blobs/sha256/<ab>/<hex>/data                every blob, once
//	oci/docker/registry/v2/repositories/<name>/_layers/sha256/<hex>/link
//	oci/docker/registry/v2/repositories/<name>/_manifests/revisions/sha256/<hex>/link
//	oci/docker/registry/v2/repositories/<name>/_manifests/tags/<tag>/current/link
//	oci/docker/registry/v2/repositories/<name>/_uploads/<uuid>/...      upload sessions
//
// <name> is <repository>/<image>; the repository (the first part) must be a
// row of type OCI_IMAGES. The files are the truth for bytes. Only this
// package writes below /data/oci.
//
// # Rows
//
// oci_manifest, oci_manifest_ref and oci_tag say who pushed what and when
// (migrations/V0400). A row is written after its file and removed before
// it, inside the store lock, so a row never claims what the store lacks. A
// crash between the two leaves a file without a row; Repair, at start,
// makes the rows match the files.
//
// # Two processes
//
// During a deploy two processes serve one volume and one database. A blob
// upload session is files plus a signed state in the URL, so any process
// can go on with it. A manifest PUT holds a shared Postgres advisory lock;
// Collect (delete, then sweep) holds it exclusively. See lock.go for why
// only the manifest PUT needs it.
package oci

import (
	"context"
	"net/http"
	"strings"
	"time"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/ingress"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/repositories"
)

// Mount is the family's path prefix. The family routes everything below it
// itself.
const Mount = "/v2"

// Family is this package's entry in internal/families.
func Family() app.Family { return app.Family{Name: "oci", Register: Register, Start: Start} }

// Register registers the mount. Reads need no role: the gate has already
// asked for a valid credential.
func Register(mux app.Mux, d *app.Deps) {
	// Only a CI run publishes here. The guard refuses everyone else before
	// the route, in this family's body shape (Refuse).
	d.Guard.Claim(ingress.Surface{Prefix: Mount + "/", Methods: []string{http.MethodPost, http.MethodPatch, http.MethodPut}, Refuse: Refuse, Challenge: Challenge})
	g, err := For(d)
	if err != nil {
		// A service whose image store cannot be opened must not serve.
		panic("oci: " + err.Error())
	}
	mux.Handle(Mount, g)
	mux.Handle(Mount+"/", g)
	d.CountWith(repositories.OCIImages.Key, g.Usage)
}

// uploadPurgeInterval is how often old upload sessions are looked for.
var uploadPurgeInterval = time.Hour

// Start opens the store, then repairs the rows and purges old upload
// sessions in the background. Both take a lock, so two processes that start
// together do the work once.
func Start(ctx context.Context, d *app.Deps) error {
	g, err := For(d)
	if err != nil {
		return err
	}
	go func() {
		if _, err := g.Repair(ctx); err != nil && ctx.Err() == nil {
			g.log.Warn("oci: the repair of the image rows failed", "error", err)
		}
		t := time.NewTicker(uploadPurgeInterval)
		defer t.Stop()
		for {
			if n, err := g.PurgeUploads(ctx, d.Config.TempMaxAge); err != nil && ctx.Err() == nil {
				g.log.Warn("oci: could not purge old upload sessions", "error", err)
			} else if n > 0 {
				g.log.Info("oci: removed old upload sessions", "count", n)
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	return nil
}

// Refuse is the body of a refused publish under /v2/: the registry's error
// envelope, with code UNAUTHORIZED for a 401 and DENIED for a 403.
func Refuse(w http.ResponseWriter, _ *http.Request, status int, message string) {
	code := "UNAUTHORIZED"
	if status == http.StatusForbidden {
		code = "DENIED"
	}
	writeError(w, status, code, message, nil)
}

// Challenge is the WWW-Authenticate value of a publish that carried no
// credential: a Bearer challenge that names /artifacts/token as the realm.
// Behind the gate it is rarely seen: the gate answers a caller with no
// credential first, naming /token.
func Challenge(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	host := ingress.Authority(r.Host)
	return `Bearer realm="` + scheme + "://" + host + ingress.RegistryTokenPath + `",service="` + host + `"`
}
