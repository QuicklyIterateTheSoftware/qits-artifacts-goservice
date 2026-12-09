// Package inventory answers "what is still here" for the node mirrors
// (qits-3020): two paged lists that a node reads whole before it deletes
// what it holds and the lists no longer name. Sync is pull, never push: a
// node may be offline when the GC runs, so it asks afterwards.
//
//	GET /artifacts/api/inventory/files?after=<cursor>&limit=<n>
//	  {"paths": ["/artifacts/maven/maven/org/x/lib/1.0/lib-1.0.jar", ...], "next": "<cursor>"|null}
//	GET /artifacts/api/inventory/digests?after=<cursor>&limit=<n>
//	  {"digests": ["sha256:...", ...], "next": "<cursor>"|null}
//
// The files list names every stored file of the maven, npm and go
// repositories, as the URL path a client asks for: the immutable files a
// node caches (maven release and timestamped snapshot files, npm tarballs, go
// version files). A Go version's .info is listed whenever the version is
// published (its .mod and .zip are stored), also when it is served derived
// from the zip rather than stored. A maven checksum (.md5, .sha1, .sha256, .sha512) is derived
// and never stored, so it is not listed: a node keeps a checksum while the
// list names the file it is the checksum of. Metadata, packuments, @v/list
// and @latest are never stored either, and a node never caches them.
//
// The digests list names every manifest the OCI store holds and every
// config, layer and child manifest such a manifest names.
//
// Both are read from the rows the GC deletes with the files, so each matches
// what the GC left at every step, and a node needs to know no GC rule.
//
// Paging is keyset: the cursor is the last entry of the page before, and a
// page with "next": null is the last one. limit is 1 to 5000 (default 5000).
//
// While the old Java service is still the upstream, this store is not the
// whole store, so neither list is complete: both answer 503, as the GC then
// deletes nothing (gc.MigrationBlock, the one switch).
package inventory

import (
	"net/http"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/gc"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
)

// MaxLimit is the largest page, and the page when no limit is asked for.
const MaxLimit = 5000

// urlPrefix turns a volume path (maven/<repository>/...) into the URL path
// a client asks for.
const urlPrefix = "/artifacts/"

// Family is this package's entry in internal/families.
func Family() app.Family {
	return app.Family{Name: "inventory", Register: Register}
}

// Register registers the two lists. The four read roles may read them; the
// node mirror's credential holds qits:agent.
func Register(mux app.Mux, d *app.Deps) {
	mux.Handle("GET /artifacts/api/inventory/files", d.Read(files(d)))
	mux.Handle("GET /artifacts/api/inventory/digests", d.Read(digests(d)))
}

type filesPage struct {
	Paths []string `json:"paths"`
	Next  *string  `json:"next"`
}

type digestsPage struct {
	Digests []string `json:"digests"`
	Next    *string  `json:"next"`
}

func files(d *app.Deps) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		after, limit, ok := page(w, r, d)
		if !ok {
			return
		}
		rows, err := d.Queries().InventoryFiles(r.Context(), store.InventoryFilesParams{
			After: strings.TrimPrefix(after, urlPrefix), MaxRows: int32(limit + 1)})
		if err != nil {
			d.Fail(w, "list the stored files", err)
			return
		}
		rows, next := cut(rows, limit)
		out := filesPage{Paths: make([]string, 0, len(rows))}
		for _, p := range rows {
			out.Paths = append(out.Paths, urlPrefix+p)
		}
		if next {
			out.Next = &out.Paths[len(out.Paths)-1]
		}
		httpkit.JSON(w, http.StatusOK, out)
	})
}

func digests(d *app.Deps) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		after, limit, ok := page(w, r, d)
		if !ok {
			return
		}
		rows, err := d.Queries().InventoryDigests(r.Context(), store.InventoryDigestsParams{
			After: after, MaxRows: int32(limit + 1)})
		if err != nil {
			d.Fail(w, "list the image digests", err)
			return
		}
		rows, next := cut(rows, limit)
		out := digestsPage{Digests: rows}
		if out.Digests == nil {
			out.Digests = []string{}
		}
		if next {
			out.Next = &out.Digests[len(out.Digests)-1]
		}
		httpkit.JSON(w, http.StatusOK, out)
	})
}

// page reads the cursor and the limit, and refuses while the list cannot be
// complete. It writes the refusal itself.
func page(w http.ResponseWriter, r *http.Request, d *app.Deps) (after string, limit int, ok bool) {
	if why := gc.MigrationBlock(d); why != "" {
		httpkit.Message(w, http.StatusServiceUnavailable, "the inventory is not complete: "+why)
		return "", 0, false
	}
	q := r.URL.Query()
	limit = MaxLimit
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			httpkit.Message(w, http.StatusBadRequest, "limit must be a whole number from 1 to "+strconv.Itoa(MaxLimit))
			return "", 0, false
		}
		limit = min(n, MaxLimit)
	}
	return q.Get("after"), limit, true
}

// cut keeps the first limit rows of a read of limit+1, and says whether a
// further page follows.
func cut(rows []string, limit int) ([]string, bool) {
	if len(rows) > limit {
		return rows[:limit], true
	}
	return rows, false
}
