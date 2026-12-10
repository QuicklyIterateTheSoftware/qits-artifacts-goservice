# qits-artifacts-goservice

The platform's artifact registry, in Go. It replaces the Java `qits-artifacts-service` (qits-3560).

- Artifact bytes are files on one private volume, `/data`.
- Postgres holds metadata only.
- The wire surface is the Java service's: Maven, npm, Go modules, OCI images, docs, SBOMs, daemon
  binaries, CI blobs, the explorer API. `docs/openapi.yml` is the Java API document.

**State:** every family is built: the wire surfaces, the explorer, the GC, the purge, and the
migration tools (backfill and pin check). `AGENTS.md` is the map of the code.

## The volume

    /data/<type>/<repository>/...    each client's own layout
    /data/maven/<repo>/<group path>/<artifact>/<version>/<file>
    /data/npm/<repo>/<package>/-/<tarball>
    /data/go/<repo>/<module>/@v/<version>.{info,mod,zip}
    /data/docs/..., /data/sboms/..., /data/daemons/..., /data/blobs/<ci-* repo>/...
    /data/oci/                       the OCI digest store (CNCF distribution's filesystem driver)
    /data/.tmp/                      uploads in progress

An upload streams to a temp file in `/data/.tmp` while it is hashed. Then it is checked, fsynced
and moved into place, so a half-written file is never visible. Temp files left by a crash are
removed at start and every hour, once they are older than `QITS_ARTIFACTS_TEMP_MAX_AGE`.

Two processes write the volume during every deploy (`update_order: start-first`). The row in
Postgres decides which writer wins a path.

## Copy from the Java service

While the upstream is on, a read that misses locally is fetched from the Java service, streamed
to the client, and stored here. A presence check asks the Java service too. A publish, the GC and
the purge never go there.

- Every request carries this service's own `qits:system` bearer, never the caller's. A read under
  `/artifacts/api/` is sent only for a caller with `qits:admin`, `qits:agent`, `qits:system` or
  `qits:ci-run`, as the Java service would demand.
- The upstream is on by default, at the Java service's wire alias
  `http://<QITS_ENVIRONMENT>-qits-artifacts:8080`. Plain http is allowed only for such an alias
  (a host with no dot) and for loopback; any other origin must be https on `qits.<domain>`.
- While it is on, nothing is deleted here: the GC sweep answers "aborted" and the purge answers
  `503`. A deleted copy would come back from the Java service with the next read.
- When the Java service fails (down, `401`/`403`/`5xx`, a broken answer, or no answer within
  4 s), a list that merges both stores answers from this store alone and logs a warning:
  `maven-metadata.xml` and its checksums, the npm packument and dist-tags, Go `@v/list` and
  `@latest`, OCI `tags/list`, content-hash reads of a version held here, and the explorer,
  docs, SBOM and CI blob lists. Such an answer carries `X-Qits-Upstream: unavailable` and
  `Cache-Control: no-store`. After the Java service fails as a whole (no answer, or a `5xx`)
  these lists skip it for 30 s; a `4xx` never starts that pause. A list of a name held only
  there still answers `502` (the explorer lists answer this store's rows, maybe none), as
  does a read of a file held only there.
- A publish that must ask the Java service whether the version is there already (a Maven or
  Go release, an npm publish or dist-tag move, a recorded content hash) fails closed: when
  the Java service does not answer within 4 s, the publish answers `502` ("cannot tell
  whether ... is already in the Java artifact service") and stores nothing. A version is
  immutable, so it must not be published twice.

## Ending the migration

The Java service is switched off only after a check that everything the platform still needs is
here. "Needs" is what the GC would keep: every pinned artifact with its dependencies, the newest
two releases of each group, npm dist-tags, `latest` and the newest image tag, SBOMs of what is
kept, and every CI blob. The backfill copies all of it, not only the pins: after the switch
nothing can be fetched from the Java service any more.

Both APIs need `qits:admin` or `qits:system`. A POST body may carry the pins as the GC takes them
(`{"pins":{...}}`); without it the service reads the five pin sources itself.

1. Start the backfill: `POST /artifacts/api/migration/backfill`. It answers `202` at once; the
   work runs in the service, one process at a time, and survives a restart or a deploy (the next
   process continues it). It refuses with `409` while the upstream is off.
2. Watch it: `GET /artifacts/api/migration/backfill`. `run.state` is `running`, `stopped` or
   `done`. `copied`, `present`, `pending` and `failed` count items and bytes; `types` splits them
   per type. `failedItems` names each failure with its reason; `run.note` says what stopped the
   run (pins that did not answer, a list of the Java service that could not be read, failed items).
   After fixing the cause, POST again: a stopped run continues and its failed items are tried again.
3. Check: `GET` or `POST /artifacts/api/migration/check`. It reads this store alone: the rows, the
   files on the volume, their size, and the digest of every file up to 4 MiB. `missing` lists each
   item that does not resolve, with the reason (`only in the old store`, `not on the volume`, ...).
   `unmatchedPins` lists pins that name nothing in either store; they do not fail the check, but
   read them (a typo in a pin shows there).
4. **Switch the upstream off (`QITS_ARTIFACTS_JAVA_ORIGIN=off`) only when the check says
   `"passed": true` and lists nothing under `missing`.** Run the check once more after the switch.

To free the Java service's disk before the switch: `POST /artifacts/api/migration/release`
(same roles). It pages the Java census and sends an item to the Java forget only when this store
holds the same identity and every blob the census lists, with that digest and size. Items not
here (`notCopied`) or not whole (`incomplete`) are counted and listed, never forgotten. It is a
dry run unless `dryRun=false`; `type=<type>` (repeatable) limits it. One release runs at a time
(`409` for a second); it is safe beside copy-on-read and a running backfill.

What the backfill cannot see: the Java service has no list of Go modules and no list of SBOM
packages. Go modules are found by name from this store, the Go pins and the `go.mod` files here;
SBOMs from the names of every artifact. A Go module that nothing here names is not copied.

## Settings

The service refuses to start when one of the first five is missing. There is no mode without
authentication.

| Setting | Default | Meaning |
|---|---|---|
| `QITS_RESOURCE_DB_URL` | required | The metadata database. |
| `QITS_RESOURCE_EVENTSTREAM_URL` | required | The event library's own database. |
| `QITS_RESOURCE_IDP_CLIENT_ID`, `..._SECRET` | required | The service's idp client. |
| `QITS_DOMAIN` | required | The platform domain. |
| `QITS_RESOURCE_IDP_URL` | from the domain | The idp. |
| `QITS_ARTIFACTS_DATA_DIR` | `/data` | The volume. |
| `QITS_ARTIFACTS_JAVA_ORIGIN` | the alias | The Java service: an origin, or `off`. Not set: `http://<QITS_ENVIRONMENT>-qits-artifacts:8080`. |
| `QITS_ENVIRONMENT` | none | The environment name the deployer sets. Without it and without `QITS_ARTIFACTS_JAVA_ORIGIN` the start fails. |
| `QITS_HTTP_ADDR`, `QITS_HTTPS_ADDR` | `:8080`, `:443` | Listen addresses. |
| `QITS_TLS_CERT_FILE`, `QITS_TLS_KEY_FILE` | none | The deployer's certificate, to start from. Without it: 8080 only. One without the other, or a pair that does not load, stops the start. |
| `QITS_SERVED_HOSTS` | none | Names served on TLS. Another name gets `421`. A new certificate is taken when it covers one of them that the held one does not. |
| `QITS_RESOURCE_CERTIFICATE_SERIAL` | none | The serial of the deployer's certificate. |
| `QITS_CERTIFICATES_CLIENT_URL` | `https://<QITS_ENVIRONMENT>-qits-certificates:8443/certificates/api/public-certificate` | Where the service fetches a new certificate, with its own bearer. Tests only. |
| `QITS_CERTIFICATES_CLIENT_ALLOWED_HOSTS` | none | Further origins that may get the bearer. Tests only. |
| `QITS_INGRESS_TLS_ENABLED`, `QITS_INGRESS_CORS_ENABLED` | `true` | Switches for TLS and CORS. Neither turns the gate off. |
| `QITS_ARTIFACTS_UPLOAD_IDLE_TIMEOUT`, `..._DOWNLOAD_STALL_TIMEOUT` | `1m` | A client that stands still loses the connection. |
| `QITS_ARTIFACTS_TEMP_MAX_AGE` | `24h` | Age at which a leftover temp file is removed. |
| `QITS_ARTIFACTS_MAX_BODY_SIZE` | `1088M` | The ceiling for every request body. |
| `QITS_ARTIFACTS_STARTUP_SEED_ENABLED` | `true` | Make the ten hosted repositories at start. |
| `QITS_ARTIFACTS_ACCESS_LOG_FILE` | none | One line per request: `<METHOD> <URI> <status>`. |
| `QITS_ARTIFACTS_DB_RETRY_DEADLINE` | `15s` | How long a statement waits for a database that is away. |
| `QITS_EVENTSTREAM_ENABLED`, `QITS_EVENTS_URL` | on, from the domain | The event bus. |
| `QITS_TELEMETRY_ENDPOINT` | `https://observability.qits.<domain>/observability/api/otel` | Logs, traces and metrics go here. Warnings, errors and a failed start also go to stderr (`docker logs`). With no endpoint, every log line goes to stderr. |

The per-family size caps are in `internal/config` (`Limits`).

Memory: process memory 40–55 MiB under 8 parallel 1 GiB transfers; the limit is 256m; killed at 64m.

## Who may call

Every request needs a credential, on 443 and on 8080. Only `/artifacts/q/health` and below is open.

- Accepted: `Bearer <JWT>`, `Bearer qits_tok_...`, `Basic <any>:qits_tok_...`, `Basic oauth2:<JWT>`,
  `Basic <client id>:<client secret>`. The handler always sees `Bearer <JWT>`.
- `GET /token` is docker's token realm. The `401` on `/v2/` names it.
- The browser session cookie opens the API document, swagger-ui and the docs files for a read.
- Only a token with `qits:ci-run` publishes on a wire surface. `qits:system` and `qits:admin` are refused.
- The explorer API under `/artifacts/api` checks roles per route.

## Building and tests

    go build ./... && go vet ./... && go test ./...
    go test ./internal/<family>/...     # one package

Internal modules (`qits.<domain>/...`) come from the platform registry. Set `GOPROXY` to the
registry and the mirror, `GONOSUMDB=qits.<domain>`, `GOAUTH=netrc`, and a netrc with a platform
credential for both hosts (`docker/Dockerfile` shows the exact values).

Tests that need Postgres start an embedded one (`pgtest` of qits-integrations-golib): nothing to
install. The first run fetches the Postgres binaries through qits-mirror, so it needs
`QITS_DOMAIN` and the same netrc. A test without its database fails; it never skips.

`sqlc generate` writes `internal/store` from `migrations/` and `internal/store/queries/`.
`sqlc diff` must be empty.

## Names

The application name (`qits-artifacts-goservice`) and the artifact names in `.config/qits/` are for
the time beside the Java service. They are decided again at the cutover. The host is `registry`,
which the Java service also claims until its release to `registry-java`; qits-dns gives the name to
qits-artifacts until then.
