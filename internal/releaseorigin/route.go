package releaseorigin

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/apigen"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-integrations-golib/apicall"
)

// Register registers the read route.
func Register(mux app.Mux, d *app.Deps) {
	gate := apicall.Roles(d.Roles, map[apicall.Operation][]string{apigen.OpListReleaseOrigins: app.ReadRoles})
	apigen.RegisterReleaseOriginController(mux, origins{d}, gate, d.Failed,
		apicall.Options{NoNewline: true, PlainHTML: true, ContentLength: true})
}

type origins struct{ d *app.Deps }

// contentType is what Quarkus sends on this route.
const contentType = "application/json;charset=UTF-8"

// ListReleaseOrigins answers every recorded version of one package, the newest
// recording first, or only the version asked for. Nothing recorded is an empty
// list, never a 404.
func (o origins) ListReleaseOrigins(ctx context.Context, call apigen.ListReleaseOriginsCall) (none apigen.ListReleaseOriginsAnswer, _ error) {
	packageType := strings.ToLower(strip(call.PackageType()))
	packageName := strip(call.PackageName())
	if packageType == "" || packageName == "" {
		return apigen.ListReleaseOrigins400(apigen.Message{Message: "packageType and packageName are required"}).With("Content-Type", contentType), nil
	}
	// A blank version is no version: the whole list.
	version := strip(call.Version())

	var rows []store.ReleaseOriginListRow
	var err error
	if version != "" {
		var row store.ReleaseOriginGetRow
		row, err = o.d.Queries().ReleaseOriginGet(ctx, store.ReleaseOriginGetParams{
			PackageType: packageType, PackageName: packageName, Version: version})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			err = nil
		case err == nil:
			rows = []store.ReleaseOriginListRow{store.ReleaseOriginListRow(row)}
		}
	} else {
		rows, err = o.d.Queries().ReleaseOriginList(ctx, store.ReleaseOriginListParams{
			PackageType: packageType, PackageName: packageName})
	}
	if err != nil {
		return none, &app.Failure{What: "list release origins", Err: err}
	}
	out := apigen.ListReleaseOriginsResponse{Origins: make([]apigen.ReleaseOriginSummary, 0, len(rows))}
	for _, r := range rows {
		row := r.ReleaseOrigin
		out.Origins = append(out.Origins, apigen.ReleaseOriginSummary{
			PackageType:               row.PackageType,
			PackageName:               row.PackageName,
			Version:                   row.Version,
			ReleaseRequestQualifiedID: row.ReleaseRequestQualifiedID,
			RepositoryName:            presentName(row, r.Renamed),
			RecordedAt:                httpkit.APIInstant(row.RecordedAt.Time),
		})
	}
	return apigen.ListReleaseOrigins200(out).With("Content-Type", contentType), nil
}
