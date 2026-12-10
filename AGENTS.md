# Map for the people who build the families

Several people work in this tree at the same time, one protocol family each. This page says what
is yours, what is shared, and how to use the shared parts.

Read first: `README.md`, then the research notes `java-surface.md` (the wire surface to
reproduce), `go-template.md` and `spike-distribution.md` (OCI) of qits-3560.

## The rules

1. **Edit only inside your own package** (`internal/<family>/`), your sqlc query file, your
   migration block, and your part of `docs/openapi.yml` if a route changes.
2. **Never edit a shared package to fit your family.** If a seam lacks something, add a small,
   additive change (a new function or field; never a changed signature or behaviour), keep its
   tests green, and say so in your report. Shared: `internal/{app,blobfs,files,httpkit,ingress,upstream,server,testkit,config,repositories,store}`,
   `migrations/migrations.go`, `main.go`.
3. **Run your own tests:** `go test ./internal/<family>/...`. The whole tree may not build while
   a neighbour is mid-edit. `go build ./...` must pass before you report.
4. **No open mode.** No switch that skips the gate, the guard or a role check, in tests too.
5. **No ORM.** SQL in your query file, `sqlc generate`, typed calls.
6. **Bounded memory.** Never hold a whole artifact in memory. Stream to `blobfs`, serve from `*os.File`.
7. **The upstream is temporary.** Keep each call to `d.Upstream` in one place per route, so
   deleting `internal/upstream` and its call sites is a small change.

## Who owns what

| Package | Mount / routes | State |
|---|---|---|
| `internal/maven` | `/artifacts/maven/` | built |
| `internal/npm` | `/artifacts/npm/` | built |
| `internal/gomod` | `/artifacts/go/` | built |
| `internal/oci` | `/v2/` | built; distribution's filesystem driver at `/data/oci`, with the platform's own front (`http.go`) |
| `internal/docs` | `/artifacts/docs/` | built |
| `internal/sbom` | `/artifacts/sboms/` | built |
| `internal/daemons` | `/artifacts/daemons/` | built |
| `internal/contenthash` | `/artifacts/content-hashes/` | built; the one content-hash ledger for maven, npm and gomod |
| `internal/blobs` | `/artifacts/api/repositories/{repo}/blobs...` | built |
| `internal/explorer` | the other `/artifacts/api/repositories/{repo}/...` reads, `store/summary` | built |
| `internal/releaseorigin` | `GET /artifacts/api/release-origins` + the event listener | built |
| `internal/gc` | `/artifacts/api/gc/...` | built; deletes nothing while the upstream is on (`migration.go`) |
| `internal/purge` | `POST /artifacts/api/applications/{application}/purge` | built; `503` while the upstream is on |
| `internal/inventory` | `GET /artifacts/api/inventory/files`, `GET /artifacts/api/inventory/digests` | built; the paged lists the node mirrors read (qits-3020); `503` while the upstream is on |
| `internal/backfill` | `/artifacts/api/migration/backfill`, `/artifacts/api/migration/check`, `/artifacts/api/migration/release` | built; the end of the migration, goes with `internal/upstream` |
| `internal/repositories` | `GET /artifacts/api/repositories`, `PUT .../{repo}`, the seeder | built |

A wire family (maven, npm, gomod, oci, docs, sbom, daemons, contenthash) owns everything below
its mount: the stub registers the mount with no method, and you route inside it (your own
`http.ServeMux` or a switch). So the 404 and 405 answers below the mount are yours, in your
family's body shape. An API family registers patterns with a method (`"GET /artifacts/api/..."`)
and wraps each in `d.Read(...)` or `d.Roles(...)`; the stubs already carry the right roles.

`internal/server/routes_test.go` lists the routes of the Java service that are still a stub and
expects `501` from each. When you build a route, move its line into your own tests and change the
expectation there (this file is the one shared test you may edit, only to remove your lines).

Other families read and delete your data only through your Go API (`internal/<family>/api.go`).
Keep it stable: add, do not rename or remove.

## The seams

Everything a handler needs comes in `*app.Deps`:

    type Deps struct {
        Config   config.Config          // limits, timeouts, domain
        DB       app.DB                 // pgx queries and Begin
        Volume   *blobfs.Store          // the files
        Files    *files.Files           // a file with its row
        Upstream *upstream.Client       // the Java service; nil-safe, "off" when not configured
        Auth     *auth.Validator
        Guard    *ingress.PublishGuard
        Tokens   app.TokenSource        // this service's own bearer
        Log      *slog.Logger
        Now      func() time.Time
    }
    func (d *Deps) Queries() *store.Queries
    func (d *Deps) Roles(roles ...string) func(http.Handler) http.Handler
    func (d *Deps) Read(h http.Handler) http.Handler       // admin, agent, system, ci-run
    func (d *Deps) Fail(w http.ResponseWriter, what string, err error)   // log + 500
    func (d *Deps) CountWith(typeKey string, c app.Counter)   // your figures in the repositories list
    func app.Lock(ctx, pool, name) (release func(), ok bool, err error)  // advisory lock

    type Family struct {
        Name      string
        Register  func(mux app.Mux, d *app.Deps)
        Hidden    []string                                   // patterns kept out of the API document
        Listeners func(d *app.Deps) []eventstream.Listener   // durable event listeners
        Start     func(ctx context.Context, d *app.Deps) error   // background work
    }

Each family exposes `func Family() app.Family`; `internal/families.All()` lists them. You do not
touch that list.

### The gate and the publish guard (`internal/ingress`)

The gate runs before every route. Your handler always sees a valid `Authorization: Bearer <JWT>`
(or, on the session paths, a browser session with no identity). `auth.ClaimsFrom(r.Context())`
gives the caller.

    d.Guard.Claim(ingress.Surface{Prefix: "/artifacts/maven/", Methods: []string{"PUT"}, Refuse: Refuse})
    type Refusal func(w http.ResponseWriter, r *http.Request, status int, message string)
    func ingress.Publisher(ctx context.Context) *auth.Claims   // the CI run of an accepted publish

The stubs have claimed every surface already. The guard lets only `qits:ci-run` publish and
refuses before your route, so a refused publish stores nothing. `Refuse` is your family's body
shape (plain text for most, `{"error":...}` for npm, the OCI envelope for `/v2/`); it is set in
your stub and yours to correct.

### The volume (`internal/blobfs`)

    func (s *Store) Stage(ctx, r io.Reader, o WriteOptions) (*Temp, error)   // temp file, hashed, checked, fsynced
    func (t *Temp) Commit(rel string, mode Mode) error                        // CreateOnly or Replace
    func (t *Temp) Discard()
    func (t *Temp) Size() int64; SHA256() string; Sum(a Algorithm) string; Open() (*os.File, error)
    func (s *Store) Write(ctx, rel, r, mode, o) (Info, error)                 // Stage + Commit
    func (s *Store) OpenFile(rel) (*os.File, Info, error); Stat; Exists; Delete; DeleteTree; Walk; TreeSize; Usage
    func blobfs.Join(segments ...string) (string, error)                      // refuses "..", "/", NUL, empty
    type WriteOptions struct { MaxBytes int64; Hashes []Algorithm; SHA256 string; Size int64; CheckSize bool }
    errors: ErrNotFound, ErrExists, ErrBadPath, ErrDigestMismatch, ErrSizeMismatch, *TooLargeError

Build every path with `repositories.Path(type, repository, segments...)` (it calls `blobfs.Join`).
Never build a path with string concatenation from request input.

### A file with its row (`internal/files`)

Use this instead of `blobfs` alone whenever the file has a `stored_file` row (every family but OCI).

    func (s *Files) Publish(ctx, t *blobfs.Temp, f files.New, within func(q *store.Queries) error) (Outcome, store.StoredFile, error)
    func (s *Files) Replace(...)                                 // for the few paths that may be overwritten
    func (s *Files) Open(ctx, path) (*os.File, store.StoredFile, error)
    func (s *Files) Get(ctx, path) (store.StoredFile, error)     // files.ErrNotFound
    func (s *Files) Delete(ctx, path) (bool, error); Touch(ctx, path) error
    Outcome: Created, Same (same bytes again: success), Different (refuse), Replaced

`within` runs in the same transaction as the row: write your family's own rows there.

### The Java service on a miss (`internal/upstream`)

    func upstream.CallerOf(r *http.Request) Caller   // the checked caller's roles, for the role rule
    func upstream.Service() Caller                    // the service's own work (backfill, Copy outside a request)
    func (c *Client) Exists(ctx, who Caller, path string) (bool, http.Header, error)   // presence checks
    func (c *Client) Fetch(ctx, who, path, o blobfs.WriteOptions) (*Fetched, error)    // stage, then you serve
    func (c *Client) Relay(w, r, path, o, extra []string, commit func(*Fetched) error) error   // stream + stage
    func upstream.WriteError(w, err) int
    errors: ErrOff, ErrNotFound, ErrUnreachable, ErrBroken, ErrServed, *StatusError

`path` is the request path as the Java service knows it (`r.URL.EscapedPath()`, with the query when
it matters). All methods work on a nil client and then report "off": `Exists` says absent, `Fetch`
and `Relay` return `ErrOff`. After `Relay` returns `ErrServed` the client has its bytes: write
nothing. A failed or partial read leaves nothing on the volume. Two identical misses at once are
safe: both stream, `files.Publish` keeps the first.

Every request carries the service's OWN `qits:system` bearer (`Options.Tokens`), never the
caller's. So the client applies the Java role rule itself: a read under `/artifacts/api/` is sent
only for a caller with a read role (or `Service()`), else `*StatusError{403}` without sending. GC
and purge paths are never sent (`ErrNeverForwarded`). No token source: nothing is sent
(`ErrNoCredential`).

Rules: a read that misses locally asks upstream. A presence check (HEAD, publish-if-changed, an
immutability rule) asks `Exists` on a local miss, and treats an error as "cannot tell" (fail
closed), not as "absent". A publish never goes upstream.

### Copy one item from the Java service (the backfill seam)

Each family copies ONE named item from the Java service into this store, with no client read. The
read path uses the same code. The backfill API will call these for every item of the Java store.

| Family | Function | One item |
|---|---|---|
| maven | `maven.Copy(ctx, d, who, repository, path)` | one file; a release pom brings its content hash. A derived file (checksum, `maven-metadata.xml`) is `maven.ErrDerived` |
| npm | `npm.CopyVersion(ctx, d, who, repository, name, version)` | tarball, version row, the Java dist-tags that name it, content hash |
| gomod | `gomod.CopyVersion(ctx, d, who, repository, module, version)` | `.info`, `.mod`, `.zip`, content hash; module and version in real case |
| oci | `oci.CopyImage(ctx, d, who, name, reference)` | manifest, config, every layer; for an index every child too. Blobs first, manifest last |
| docs | `docs.Copy(ctx, d, who, repository, name, version)` | the version's description and every file |
| sbom | `sbom.Copy(ctx, d, who, packageType, packageName, version)` | one document |
| daemons | `daemons.Copy(ctx, d, who, name, version)` | one binary with Java's publish time |
| blobs | `blobs.Import(ctx, d, who, repository, id)` | the bytes of one blob (`id`: its SHA-256) and its records. Call `blobs.ImportRecords` once per repository first, else each call reads the whole Java record list |

All return `(copied bool, bytes int64, err error)` and are idempotent:

- Already here: `(false, 0, nil)`. A half copy is completed by the next call.
- The Java service does not have it: an error that wraps `upstream.ErrNotFound`. Upstream off:
  `upstream.ErrOff`. A broken body: wraps `upstream.ErrBroken`, and nothing stays on the volume.
- `bytes` counts the artifact bytes fetched in this call, not the JSON around them.
- `copied` may be true beside an error when a part was stored before the failure (an image's
  blobs, a pom whose content hash could not be read). Call again.
- `who` is `upstream.Service()` outside a request, or `upstream.CallerOf(r)` inside one.

### HTTP helpers (`internal/httpkit`)

    Upload(w, r, idle) io.Reader          // the body with the idle timeout; pass it to Stage
    UploadFailure(w, err) bool            // writes the bare 413 of the global ceiling
    WriteTooLarge(w, limit)               // the 413 with {"message": ...} for a route's own cap
    TooLargeBare(w); CapMessage(limit); Close(w)   // Close: "Connection: close" on a refusal
    SendFile(w, r, status, f, size, stall) error   // sendfile on plain connections, stall timeout
    MetaHeaders(r) []Meta; CheckMeta(meta) string  // X-Artifacts-Meta-*; keys come back in lower case
    Segments(r) []string                  // raw path segments, each unescaped once
    JSON, Message ({"message":...}), Text, NotImplemented, Instant(t) (Java's Instant.toString)

The two kinds of 413: the global ceiling answers with **no body** (`TooLargeBare`, done for you by
`server` for a declared length and by `UploadFailure` for a chunked body); a route's own cap answers
with a JSON message (`WriteTooLarge`), or your family's own shape.

### Repositories (`internal/repositories`)

    func Find(ctx, db, name string, want Type) (store.Repository, error)   // ErrNotFound, ErrWrongType
    func Path(t Type, repository string, segments ...string) (string, error)
    Types: CIScreenshots, CIVideos, CIBaselines, OCIImages, NPMPackages, MavenPackages, DaemonBinaries, Docs, SBOMs, GoModules

## Building a family: the pattern

`internal/server/example_family_test.go` is a complete family (publish, serve, copy on a miss)
that compiles and is tested against a fake Java service. The core of it:

    func (h *example) put(w http.ResponseWriter, r *http.Request) {      // the guard let only a CI run in
        d := h.d
        repo, path, ok := h.locate(w, r)                                 // repositories.Find + repositories.Path
        if !ok { return }
        if _, err := d.Files.Get(r.Context(), path); errors.Is(err, files.ErrNotFound) {
            there, _, err := d.Upstream.Exists(r.Context(), upstream.CallerOf(r), r.URL.EscapedPath())
            if err != nil { upstream.WriteError(w, err); return }        // fail closed
            if there { httpkit.Close(w); httpkit.Message(w, 403, "already published"); return }
        }
        temp, err := d.Volume.Stage(r.Context(), httpkit.Upload(w, r, d.Config.UploadIdleTimeout),
            blobfs.WriteOptions{MaxBytes: cap, Hashes: []blobfs.Algorithm{blobfs.SHA1}})
        if err != nil { /* httpkit.UploadFailure, *blobfs.TooLargeError, else 400 */ return }
        outcome, _, err := d.Files.Publish(r.Context(), temp, files.New{Path: path, Repository: repo,
            ContentType: r.Header.Get("Content-Type"), PublishedBy: ingress.Publisher(r.Context()).Subject},
            func(q *store.Queries) error { return nil /* your rows, same transaction */ })
        switch {
        case err != nil:                 d.Fail(w, "publish", err)
        case outcome == files.Different: httpkit.Message(w, 403, "already published")
        default:                         w.WriteHeader(201)              // Created or Same
        }
    }

    func (h *example) get(w http.ResponseWriter, r *http.Request) {      // also serves HEAD
        f, row, err := d.Files.Open(r.Context(), path)
        if errors.Is(err, files.ErrNotFound) {                           // local miss: copy from Java
            err := d.Upstream.Relay(w, r, r.URL.EscapedPath(), blobfs.WriteOptions{MaxBytes: cap}, nil,
                func(got *upstream.Fetched) error {
                    _, _, err := d.Files.Publish(r.Context(), got.Temp, files.New{Path: path, Repository: repo,
                        ContentType: got.Header.Get("Content-Type"), Source: files.SourceUpstream}, nil)
                    return err
                })
            if err != nil && !errors.Is(err, upstream.ErrServed) { upstream.WriteError(w, err) }
            return
        }
        defer f.Close()
        httpkit.SendFile(w, r, 200, f, row.SizeBytes, d.Config.DownloadStallTimeout)
    }

## The volume layout

    /data/maven/<repo>/<group path>/<artifact>/<version>/<file>
    /data/npm/<repo>/<package>/-/<tarball>
    /data/go/<repo>/<module path>/@v/<version>.{info,mod,zip}
    /data/docs/<repo>/..., /data/sboms/<repo>/..., /data/daemons/<repo>/...
    /data/blobs/<ci-* repo>/...
    /data/oci/                                      distribution's own layout; only internal/oci writes here
    /data/.tmp/                                     only blobfs writes here

The first directory comes from the repository type (`Type.Dir`), the second is the repository
name. Below that, the layout is your family's: use the layout the client already knows, so a
person can find a file by its coordinates. Document yours in your package comment.

## Two writers

During every deploy two processes serve and write the same volume and database. So:

- **Stage, then commit.** Never write a final path directly. `blobfs.Stage` gives a unique temp
  name; `Commit` renames or links it into place.
- **The row decides.** A file is served only when its `stored_file` row exists. The first writer
  of a row wins; `files.Publish` does this for you. A file without a row is not there.
- **First writer wins** on an immutable path: `files.Publish` (or `blobfs.CreateOnly`). Never
  "check, then write".
- **Derived documents** (a Maven `maven-metadata.xml`, an npm packument, a Go `list`) are built
  from rows at read time, or rewritten under `SELECT ... FOR UPDATE` on a row both processes
  lock. Do not keep them in memory between requests: the other process does not see your memory.
- **Run-once work** (a GC sweep, a purge) takes `app.Lock(ctx, pool, "<family>:<what>")` and
  skips when it does not get it.
- **Temp cleanup** only removes old files (`TempMaxAge`); a young temp file may be the other
  process's upload. Never clean `/data/.tmp` yourself.
- **No caches of "what exists"** in process memory, unless a stale entry is harmless.

## Migrations

`migrations/` is one directory, split into blocks of version numbers. Each block has its own
history table, so the order in which families add files does not matter.

| Block | Versions | History table | Query file |
|---|---|---|---|
| base (shared) | V0001-V0099 | `schema_migrations` | `queries/base.sql` |
| maven | V0100-V0199 | `schema_migrations_maven` | `queries/maven.sql` |
| npm | V0200-V0299 | `schema_migrations_npm` | `queries/npm.sql` |
| gomod | V0300-V0399 | `schema_migrations_gomod` | `queries/gomod.sql` |
| oci | V0400-V0499 | `schema_migrations_oci` | `queries/oci.sql` |
| docs | V0500-V0599 | `schema_migrations_docs` | `queries/docs.sql` |
| sbom | V0600-V0699 | `schema_migrations_sbom` | `queries/sbom.sql` |
| daemons | V0700-V0799 | `schema_migrations_daemons` | `queries/daemons.sql` |
| contenthash | V0800-V0899 | `schema_migrations_contenthash` | `queries/contenthash.sql` |
| blobs | V0900-V0999 | `schema_migrations_blobs` | `queries/blobs.sql` |
| explorer | V1000-V1099 | `schema_migrations_explorer` | `queries/explorer.sql` |
| releaseorigin | V1100-V1199 | `schema_migrations_releaseorigin` | `queries/releaseorigin.sql` |
| gc | V1200-V1299 | `schema_migrations_gc` | `queries/gc.sql` |
| purge | V1300-V1399 | `schema_migrations_purge` | `queries/purge.sql` |
| backfill | V1400-V1499 | `schema_migrations_backfill` | `queries/backfill.sql` |

- Your first file is the first number of your block: `V0100__maven_<what>.sql`. Four digits.
- Why a table per block: the migrator of qits-integrations-golib accepts gaps, but it refuses a
  file whose version is below the newest applied one. With one shared history, maven could never
  add V0101 after npm applied V0200. `migrations/migrations_test.go` proves both facts.
- A file may reference the shared tables (`repository`, `stored_file`); the base block is
  applied first. It must not reference another family's tables: that family may not have
  released its file yet.
- Never edit a file that was applied. Add the next number.
- Prefix your table names with your family (`maven_version`, `npm_dist_tag`).
- sqlc reads the whole directory. After a change: `sqlc generate` (`~/go/bin/sqlc`), commit
  `internal/store`. Generated files are per query file (`maven.sql.go`); `models.go` is shared
  and regenerated, so expect a merge there: regenerate, do not hand-merge.
- Prefix query names with your family too (`MavenListVersions`), so two files cannot define the
  same name.

### The shared tables

- `repository(name, type, created_at)`.
- `stored_file(path, repository, size_bytes, sha256, sha1, md5, sha512, content_type, stored_at,
  accessed_at, published_by, source, meta)`: one row per file outside `/data/oci`. `stored_at`
  is when the bytes first arrived and never moves (the GC grace window reads it). `source` is
  `publish` or `upstream`. `meta` is a JSON object for key-values of that one file. Keep
  coordinates (group, artifact, version, tag) in your own tables, with `path` as the link.

## Events

`main` builds one event bus (qits-eventstream-golib) on the service's own eventstream database
and runs every listener a family returns from `Family.Listeners`. `internal/releaseorigin` only
has to return its `eventstream.Listener` (the consumer id is fixed there) and write `Handle`.
`main` also runs one listener that is no family's: `internal/certificate`
(`qits-artifacts-goservice.certificates`, on `CertificateIssued` and `CertificateExpiring`). It
tells the certificate holder (qits-integrations-golib `tlscert`) to fetch, so the service serves a
new certificate with no restart (qits-3258).
Delivery is at least once: make `Handle` idempotent. The service publishes no event today.

## Tests

    func TestMain(m *testing.M) { testkit.Main(m) }        // once per test package that needs Postgres

    env := testkit.Start(t, testkit.Options{
        Families: []app.Family{repositories.Family(), maven.Family()},   // yours + the seeded repositories
        Java:     javaHandler,                                           // optional: a fake Java service; nil = upstream off
        Config:   func(c *config.Config) { c.Limits.Maven = 1024 },      // optional
    })
    env.URL                      // the service behind the real gate and guard
    env.Idp.CIRun(t), .Agent(t), .Admin(t), .System(t)      // real RS256 bearers
    env.Idp.Mint(t, roles, claims)                          // any other token
    testkit.LiveToken, testkit.Basic(user, password), testkit.GrantClientID/Secret, testkit.LiveSession
    env.Request(t, method, path, bearer, body) / env.Do(t, req)
    env.Deps, env.Pool, env.Data                            // seed rows, look at the volume
    testkit.Database(t), testkit.Volume(t)                  // without a server

- Postgres is embedded (`pgtest`), one per test package, a fresh schema per `Database`/`Start`.
  Needs `QITS_DOMAIN` and the netrc the first time (README, "Building and tests").
- Test each route with the upstream off **and** on. With it on, test: miss then copy, the second
  read is local, a presence check sees a Java-only artifact, a broken Java body leaves nothing.
- Test two writers: open a second view of the volume (`blobfs.Open(env.Data)`), build a second
  `files.Files` on it with `env.Pool`, and publish the same path from both at once
  (`internal/files/files_test.go` shows it).
- The body shapes, status codes and header spellings to match are in `java-surface.md`.

## Contract states

`internal/contracts` holds the service to the Java service's contracts: `TestGoldenMasters` replays
the Java recordings in `golden-masters/` (54 states, 145 operations, and the backfill's own: see
`states_backfill_test.go`), `TestConsumerPacts` verifies
the pacts the consumers published for `qits-artifacts-goservice`. Both start the whole service, once
per provider state, and both fail for a family that is still a stub. That is expected.

**See your own list.** One sub-test per operation or interaction, grouped by family:

    go test ./internal/contracts/ -run 'TestGoldenMasters/maven' -v
    go test ./internal/contracts/ -run 'TestConsumerPacts/maven' -v
    QITS_CONTRACT_STATUS=<file> go test ./internal/contracts/ -run 'TestGoldenMasters|TestConsumerPacts' -count=1

The last one writes every failure with one line on why (stub, status, header, body). The tests link
`libpact_ffi`: set `CGO_LDFLAGS=-L<dir>` and `LD_LIBRARY_PATH=<dir>` (without them the package does
not link, and `go test ./...` reports a build failure for it). `TestConsumerPacts` reads the
pacts from `QITS_DEPLOYED_PACTS_DIR`, or fetches them with the `qits` CLI.

**Provider states.** The registry is `internal/contracts/states` (no test imports, so your package
may import it). Each state has a default set-up in `internal/contracts/states_*_test.go`: a port of
the Java `ProviderStates`, which publishes through the real routes with a `qits:ci-run` token and
never touches a table. What HTTP cannot do (a row no route writes) is a gap, listed in the status
file under your family. Close it from your own package, in an `init()`:

```go
// internal/<family>/contractstates.go
func init() {
    states.After("<family>", "a daemon with two versions", func(c *states.Context, params map[string]string) error {
        // c.Deps: your tables. c.Expect(states.Request{...}, 201): this service's HTTP API.
        return nil
    })
}
```

- **A fixed publish time** needs no step and no wire feature. The contract tests give the service a
  test clock (`states.Clock` as `Deps.Now`), and a set-up request holds it with
  `states.Request{..., At: states.MustTime("2026-02-03T09:30:00Z")}`. So stamp every publish with
  `d.Clock()`: never `time.Now()`, never SQL `now()` or a column default.
- `states.After(family, state, step)`: a step after the default set-up. Use this.
- `states.Register(state, setup)`: replace the default set-up; return the state's params.
- `internal/releaseorigin/contractstates.go` is the example.
- Do not edit `states_*_test.go` to work around your routes: fix the route, or add a step.

**Entity docs.** A new table needs one line in the `Tables` map of
`internal/contracts/entitydocs_test.go` (the one place there a family edits), then
`QITS_GOLDEN_UPDATE=true go test ./internal/contracts/ -run TestEntity -count=1`.

**An outbound call** needs a pact: add a row in `internal/contracts/pacts_test.go` (the seams are
marked there), or `TestEveryCallHasAPact` fails.

## Known differences from the Java service (decide in your family, or ask)

- **`X-Artifacts-Meta-*` keys arrive in lower case.** Go canonicalises header names, and HTTP/2
  sends them in lower case anyway; the client's spelling cannot be recovered. `MetaHeaders`
  returns lower-case keys.
- **`qits:system` passes every `d.Roles` check** (owner ruling qits-3092; the library does this).
  The Java service refuses `qits:system` on some routes (blob upload). The publish guard stays
  strict: only `qits:ci-run`.
- **An escaped slash passes the gate** unless it makes a dot segment or an empty segment
  (`ingress.Ambiguous`). The Java service's routes take `%40qits%2Fui` and
  `alpha%2Ffirst-story%2Fuser-story.md` (pact-js sends them), but the Java gate lets only
  `@scope%2fname` through. A path with `%2f` never matches an anonymous or a session path.
- **A path with `..`** (in any spelling) gets the gate's `400`, also where the Java route would
  answer its own `404`. No pact and no golden master needs the 404.
- **The gate's 401 body** comes from the library: `{"errors":[{"code","detail":null,"message"}]}`
  plus a newline. The Java body has the keys in another order.
- **A Basic credential on a publish** reaches the guard as the Bearer the gate made of it, so the
  guard judges its roles. The guard's "not a Basic credential" answer only shows without the gate.
- **`/artifacts/token`** only answers its `401` Basic challenge: behind the gate it never sees a
  Basic credential. docker uses `/token`.
- **Logs** go to the telemetry endpoint (from `QITS_TELEMETRY_ENDPOINT`, else from the
  domain). Warnings, errors and a failed start also go to stderr; with no endpoint, every line
  does (`logger.go`). The other Go services log to the endpoint only.
