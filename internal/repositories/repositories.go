// Package repositories owns the repository rows: the ensure and list routes
// under /artifacts/api/repositories, the ten repositories made at start, and
// the lookup every family uses (java-surface.md, 14.2 and 14.3).
//
// It is shared: a family reads through Find and Path and does not write the
// table.
package repositories

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/apigen"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/app"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/blobfs"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/httpkit"
	"qits.wohlben.eu/qits-artifacts-goservice/internal/store"
	"qits.wohlben.eu/qits-integrations-golib/apicall"
)

// Family is this package's entry in internal/families.
func Family() app.Family {
	return app.Family{
		Name: "repositories", Register: Register, Start: start,
		// The Java service leaves the PUT out of its API document.
		Hidden: []string{"PUT /artifacts/api/repositories/{repo}"},
	}
}

// Register registers the two routes.
func Register(mux app.Mux, d *app.Deps) {
	h := &handlers{d}
	gate := apicall.Roles(d.Roles, map[apicall.Operation][]string{apigen.OpListRepositories: app.ReadRoles})
	apigen.RegisterRepositoryController(mux, h, gate, d.Failed, apicall.Options{NoNewline: true, ContentLength: true})
	mux.Handle("PUT /artifacts/api/repositories/{repo}", d.Roles(app.RoleSystem)(http.HandlerFunc(h.ensure)))
}

// start makes the seeded repositories unless the setting turns it off. A
// failure is logged and does not stop the start: the next start tries again.
func start(ctx context.Context, d *app.Deps) error {
	if !d.Config.SeedRepositories {
		return nil
	}
	if err := EnsureSeeds(ctx, d.DB); err != nil {
		d.Log.Error("Artifacts default-repository seed failed; the instance is usable and the next start retries", "error", err)
	}
	return nil
}

// EnsureSeeds makes the ten seeded repositories. A row that is there stays
// as it is. The first name that is there with another type stops the run.
func EnsureSeeds(ctx context.Context, db store.DBTX) error {
	for _, s := range Seeds {
		if _, err := Ensure(ctx, db, s.Name, s.Type.Key); err != nil {
			return err
		}
	}
	return nil
}

// Refused is an ensure the rules refuse; the route answers 400 with Message.
type Refused struct{ Message string }

func (r *Refused) Error() string { return r.Message }

// Ensure returns the repository row, making it when it is not there. typeName
// is the wire form or the stored form. The same name with the same type is
// returned unchanged; another type is a *Refused: a type never changes. Two
// processes may ensure the same name at once: the row's primary key decides,
// and both get the same row.
func Ensure(ctx context.Context, db store.DBTX, name, typeName string) (store.Repository, error) {
	key := KeyOf(typeName)
	if _, ok := TypeOf(key); !ok {
		if key == "" {
			return store.Repository{}, &Refused{"repository type is required"}
		}
		return store.Repository{}, &Refused{fmt.Sprintf("Unknown repository type: %s (registered: %s)", key, registeredKeys())}
	}
	if strings.TrimSpace(name) == "" {
		return store.Repository{}, &Refused{"repository name is required"}
	}
	if len(name) > 255 {
		return store.Repository{}, &Refused{"repository name is longer than 255 characters"}
	}
	q := store.New(db)
	row, err := q.EnsureRepository(ctx, store.EnsureRepositoryParams{Name: name, Type: key})
	if errors.Is(err, pgx.ErrNoRows) {
		row, err = q.GetRepository(ctx, name)
	}
	if err != nil {
		return store.Repository{}, err
	}
	if row.Type != key {
		return store.Repository{}, &Refused{fmt.Sprintf("Repository '%s' already exists with type %s", name, row.Type)}
	}
	return row, nil
}

// Errors of Find.
var (
	// ErrNotFound: no repository with that name.
	ErrNotFound = errors.New("repositories: no such repository")
	// ErrWrongType: the repository is there, with another type than the
	// family serves. The wire families answer it like a missing one.
	ErrWrongType = errors.New("repositories: the repository has another type")
)

// Find returns the repository name when it has type want. A database error
// is returned as it is: never answer 404 for it, a repository that exists
// would look gone during a database restart.
func Find(ctx context.Context, db store.DBTX, name string, want Type) (store.Repository, error) {
	row, err := store.New(db).GetRepository(ctx, name)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.Repository{}, ErrNotFound
	}
	if err != nil {
		return store.Repository{}, err
	}
	if row.Type != want.Key {
		return store.Repository{}, ErrWrongType
	}
	return row, nil
}

// FindAny returns the repository row and matching Type when its type is one of wants.
func FindAny(ctx context.Context, db store.DBTX, name string, wants ...Type) (store.Repository, Type, error) {
	row, err := store.New(db).GetRepository(ctx, name)
	if errors.Is(err, pgx.ErrNoRows) {
		return store.Repository{}, Type{}, ErrNotFound
	}
	if err != nil {
		return store.Repository{}, Type{}, err
	}
	for _, want := range wants {
		if row.Type == want.Key {
			return row, want, nil
		}
	}
	return store.Repository{}, Type{}, ErrWrongType
}

// Path builds a file's path on the volume: <type dir>/<repository>/<segments...>.
// A segment may not hold a slash; pass each path level as its own segment.
// It returns blobfs.ErrBadPath for a name that is not safe as a file name.
func Path(t Type, repository string, segments ...string) (string, error) {
	return blobfs.Join(append([]string{t.Dir, repository}, segments...)...)
}

type handlers struct{ d *app.Deps }

type repositoryJSON struct {
	Name      string `json:"name"`
	Type      string `json:"type"`
	CreatedAt string `json:"createdAt"`
}

func describe(row store.Repository) repositoryJSON {
	t, _ := TypeOf(row.Type)
	return repositoryJSON{Name: row.Name, Type: t.Wire(), CreatedAt: httpkit.Instant(row.CreatedAt.Time)}
}

// ensure is PUT /artifacts/api/repositories/{repo}: 200 for a new row and
// for one that was there.
func (h *handlers) ensure(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Type *string `json:"type"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		httpkit.Message(w, http.StatusBadRequest, "the request body is not JSON with a type")
		return
	}
	if body.Type == nil {
		httpkit.Message(w, http.StatusBadRequest, "repository type is required")
		return
	}
	row, err := Ensure(r.Context(), h.d.DB, r.PathValue("repo"), *body.Type)
	var refused *Refused
	switch {
	case errors.As(err, &refused):
		httpkit.Message(w, http.StatusBadRequest, refused.Message)
	case err != nil:
		h.d.Fail(w, r, "ensuring a repository", err)
	default:
		httpkit.JSON(w, http.StatusOK, map[string]any{"repository": describe(row)})
	}
}

// ListRepositories is every repository of a registered type, by name, with its
// item count and size.
func (h *handlers) ListRepositories(ctx context.Context, _ apigen.ListRepositoriesCall) (none apigen.ListRepositoriesAnswer, _ error) {
	q := h.d.Queries()
	rows, err := q.ListRepositories(ctx)
	if err != nil {
		return none, &app.Failure{What: "listing the repositories", Err: err}
	}
	totals, err := q.RepositoryFileTotals(ctx)
	if err != nil {
		return none, &app.Failure{What: "counting the stored files", Err: err}
	}
	files := map[string]store.RepositoryFileTotalsRow{}
	for _, t := range totals {
		files[t.Repository] = t
	}
	out := make([]apigen.RepositorySummary, 0, len(rows))
	for _, row := range rows {
		t, ok := TypeOf(row.Type)
		if !ok || t.Proxy {
			continue // a proxy or unregistered type is excluded from the hosted repository list
		}
		items, size := files[row.Name].Files, files[row.Name].Bytes
		if count := h.d.CounterOf(row.Type); count != nil {
			if items, size, err = count(ctx, row.Name); err != nil {
				return none, &app.Failure{What: "counting repository " + row.Name, Err: err}
			}
		}
		out = append(out, apigen.RepositorySummary{
			Name: row.Name, Type: t.Wire(), CreatedAt: httpkit.APIInstant(row.CreatedAt.Time), ItemCount: items, SizeBytes: size,
		})
	}
	return apigen.ListRepositories200(apigen.ListRepositoriesResponse{Repositories: out}), nil
}
