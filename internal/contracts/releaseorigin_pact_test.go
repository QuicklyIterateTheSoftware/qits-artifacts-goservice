package contracts_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	eventstream "qits.wohlben.eu/qits-eventstream-golib"
	githostgoldenmasters "qits.wohlben.eu/qits-githost-golden-masters"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
	releasegoldenmasters "qits.wohlben.eu/qits-release-golden-masters"

	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/releaseorigin"
)

// releaseOriginPacts are what the release-origin listener reads of the two
// events it subscribes to (releaseorigin.Events), from the payloads their
// providers recorded, through the service's real listener
// (releaseorigin.Listeners): its Handle decodes the event and writes the row
// through the sqlc query, here over a database that keeps the statement's
// arguments instead of running it.
func releaseOriginPacts(t *testing.T) []contracts.ConsumerPact {
	release := contracts.MustReadGoldenMasters(t, releasegoldenmasters.FS, "qits-release-service")
	githost := contracts.MustReadGoldenMasters(t, githostgoldenmasters.FS, "qits-githost-goservice")
	return []contracts.ConsumerPact{
		// SoftwareRelease: the coordinates (packageType, packageName, version),
		// the origin (releaseRequestQualifiedId, repoName) and what a rename
		// later joins by (repoId, projectId). The payload's other members are
		// not read.
		release.EventPact(t, "qits-artifacts-goservice", contracts.GoldenEvent{
			Event: releaseorigin.EventName, Scenario: "release", Listener: releaseorigin.ConsumerID,
			Consumes: []string{"packageType", "packageName", "version", "releaseRequestQualifiedId", "repoName", "repoId", "projectId"},
			Handle: func(ctx context.Context, payload []byte) error {
				var sent struct{ PackageType, PackageName, Version, RepoName, RepoID string }
				if err := json.Unmarshal(payload, &sent); err != nil {
					return err
				}
				db, err := handleReleaseOrigin(ctx, releaseorigin.EventName, payload)
				if err != nil {
					return err
				}
				return db.sawExec(sent.PackageType, sent.PackageName, sent.Version, sent.RepoName, sent.RepoID)
			},
		}),
		githost.EventPact(t, "qits-artifacts-goservice", contracts.GoldenEvent{
			Event: releaseorigin.RenameEventName, Scenario: "a-repository-is-archived", Listener: releaseorigin.ConsumerID,
			Consumes: []string{"repositoryId", "newName"},
			Handle: func(ctx context.Context, payload []byte) error {
				var sent struct{ RepositoryID, NewName string }
				if err := json.Unmarshal(payload, &sent); err != nil {
					return err
				}
				db, err := handleReleaseOrigin(ctx, releaseorigin.RenameEventName, payload)
				if err != nil {
					return err
				}
				return db.sawExec(sent.RepositoryID, sent.NewName)
			},
		}),
	}
}

// handleReleaseOrigin gives the payload to the listener's real Handle.
func handleReleaseOrigin(ctx context.Context, name string, payload []byte) (*recordingDB, error) {
	db := &recordingDB{}
	d := &app.Deps{DB: db, Log: slog.New(slog.DiscardHandler)}
	l := releaseorigin.Listeners(d)[0]
	f := eventstream.Frame{ID: "contract-event", Name: name, Payload: string(payload), OccurredAt: time.Now()}
	if !l.Selects(f) {
		return nil, fmt.Errorf("the listener does not select the %s", name)
	}
	return db, l.Handle(ctx, nil, f)
}

// recordingDB is an app.DB that keeps the arguments of every statement.
type recordingDB struct{ args [][]any }

func (r *recordingDB) Exec(_ context.Context, _ string, args ...any) (pgconn.CommandTag, error) {
	r.args = append(r.args, args)
	return pgconn.CommandTag{}, nil
}
func (r *recordingDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, fmt.Errorf("unexpected query")
}
func (r *recordingDB) QueryRow(context.Context, string, ...any) pgx.Row { return nil }
func (r *recordingDB) Begin(context.Context) (pgx.Tx, error) {
	return nil, fmt.Errorf("unexpected begin")
}

// sawExec says whether one statement carried every wanted string argument
// (as a value or through a pointer).
func (r *recordingDB) sawExec(want ...string) error {
	if len(r.args) != 1 {
		return fmt.Errorf("the listener ran %d statements, want 1", len(r.args))
	}
	have := map[string]bool{}
	for _, a := range r.args[0] {
		switch v := a.(type) {
		case string:
			have[v] = true
		case *string:
			if v != nil {
				have[*v] = true
			}
		}
	}
	for _, w := range want {
		if !have[w] {
			return fmt.Errorf("the statement does not carry %q: %v", w, r.args[0])
		}
	}
	return nil
}
