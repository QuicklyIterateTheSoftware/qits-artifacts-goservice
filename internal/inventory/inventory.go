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
// It also names every blob of the ci-baselines repository, as
// /artifacts/api/repositories/ci-baselines/blobs/<sha256> (qits-5367): every
// web app release reads thousands of them. The other blob repositories
// are not listed, because a node does not cache them.
//
// The digests list names every manifest the OCI store holds and every
// config, layer and child manifest such a manifest names.
//
// Both are read from the rows the GC deletes with the files, so each matches
// what the GC left at every step, and a node needs to know no GC rule.
//
// Paging is keyset: the cursor is the last entry of the page before, and a
// page with "next": null is the last one. limit is 1 to 5000 (default 5000).
package inventory

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/apigen"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-integrations-golib/apicall"
)

// MaxLimit is the largest page, and the page when no limit is asked for.
const MaxLimit = 5000

// urlPrefix turns a path of the files query (maven/<repository>/...,
// api/repositories/...) into the URL path a client asks for.
const urlPrefix = "/artifacts/"

// Family is this package's entry in internal/families.
func Family() app.Family {
	return app.Family{
		Name:     "inventory",
		Register: Register,
	}
}

// Register registers the two lists. The four read roles may read them; the
// node mirror's credential holds qits:agent.
func Register(mux app.Mux, d *app.Deps) {
	gate := apicall.Roles(d.Roles, map[apicall.Operation][]string{
		apigen.OpListInventoryFiles:   app.ReadRoles,
		apigen.OpListInventoryDigests: app.ReadRoles,
	})
	apigen.RegisterInventory(mux, lists{d}, gate, d.Failed, apicall.Options{NoNewline: true, ContentLength: true})
}

type lists struct{ d *app.Deps }

func (l lists) ListInventoryFiles(ctx context.Context, call apigen.ListInventoryFilesCall) (none apigen.ListInventoryFilesAnswer, _ error) {
	limit, err := limitOf(call.Limit())
	if err != nil {
		return apigen.ListInventoryFiles400(apigen.Message{Message: err.Error()}), nil
	}
	rows, err := l.d.Queries().InventoryFiles(ctx, store.InventoryFilesParams{
		After: strings.TrimPrefix(call.After(), urlPrefix), MaxRows: int32(limit + 1)})
	if err != nil {
		return none, &app.Failure{What: "list the stored files", Err: err}
	}
	rows, next := cut(rows, limit)
	out := apigen.InventoryFilesPage{Paths: make([]string, 0, len(rows)), Next: nil}
	for _, p := range rows {
		out.Paths = append(out.Paths, urlPrefix+p)
	}
	if next {
		out.Next = &out.Paths[len(out.Paths)-1]
	}
	return apigen.ListInventoryFiles200(out), nil
}

func (l lists) ListInventoryDigests(ctx context.Context, call apigen.ListInventoryDigestsCall) (none apigen.ListInventoryDigestsAnswer, _ error) {
	limit, err := limitOf(call.Limit())
	if err != nil {
		return apigen.ListInventoryDigests400(apigen.Message{Message: err.Error()}), nil
	}
	rows, err := l.d.Queries().InventoryDigests(ctx, store.InventoryDigestsParams{After: call.After(), MaxRows: int32(limit + 1)})
	if err != nil {
		return none, &app.Failure{What: "list the image digests", Err: err}
	}
	rows, next := cut(rows, limit)
	out := apigen.InventoryDigestsPage{Digests: rows, Next: nil}
	if out.Digests == nil {
		out.Digests = []string{}
	}
	if next {
		out.Next = &out.Digests[len(out.Digests)-1]
	}
	return apigen.ListInventoryDigests200(out), nil
}

// limitOf is the page's size: the largest without a limit, and for one that is larger.
func limitOf(asked *int32, err error) (int, error) {
	limit := MaxLimit
	var wrong *apicall.ParameterError
	switch {
	case asked != nil:
		limit = int(*asked)
	case errors.Is(err, apicall.ErrEmpty):
	case errors.As(err, &wrong):
		limit, err = strconv.Atoi(wrong.Value) // a number above int32
		if err != nil {
			limit = 0
		}
	}
	if limit < 1 {
		return 0, errors.New("limit must be a whole number from 1 to " + strconv.Itoa(MaxLimit))
	}
	return min(limit, MaxLimit), nil
}

// cut keeps the first limit rows of a read of limit+1, and says whether a
// further page follows.
func cut(rows []string, limit int) ([]string, bool) {
	if len(rows) > limit {
		return rows[:limit], true
	}
	return rows, false
}
