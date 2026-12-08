# qits-artifacts-goservice

The platform's artifact registry, in Go. It replaces the Java `qits-artifacts-service` (qits-3560).

- Artifact bytes are files on one private volume, `/data`.
- Postgres holds metadata only.
- The wire surface is the Java service's: Maven, npm, Go modules, OCI images, docs, SBOMs, daemon
  binaries, CI blobs, the explorer API. `docs/openapi.yml` is the Java API document.

**State:** this is the shared base. The gate, the publish guard, the volume layer, the copy from
the Java service, the repositories API and the seeder work. Every other family is a stub that
registers its routes with the right roles and answers `501`. `AGENTS.md` is the map for the people
who build the families.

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

With `QITS_ARTIFACTS_JAVA_ORIGIN` set, a read that misses locally is fetched from the Java service
with the caller's credential, streamed to the client, and stored here. A presence check asks the
Java service too. A publish never goes there. With the setting empty, this service runs alone.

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
| `QITS_ARTIFACTS_JAVA_ORIGIN` | empty | `scheme://host[:port]` of the Java service. Empty: off. |
| `QITS_HTTP_ADDR`, `QITS_HTTPS_ADDR` | `:8080`, `:443` | Listen addresses. |
| `QITS_TLS_CERT_FILE`, `QITS_TLS_KEY_FILE` | none | The deployer's certificate. Without it: 8080 only. |
| `QITS_SERVED_HOSTS` | none | Names served on TLS. Another name gets `421`. |
| `QITS_INGRESS_TLS_ENABLED`, `QITS_INGRESS_CORS_ENABLED` | `true` | Switches for TLS and CORS. Neither turns the gate off. |
| `QITS_ARTIFACTS_UPLOAD_IDLE_TIMEOUT`, `..._DOWNLOAD_STALL_TIMEOUT` | `1m` | A client that stands still loses the connection. |
| `QITS_ARTIFACTS_TEMP_MAX_AGE` | `24h` | Age at which a leftover temp file is removed. |
| `QITS_ARTIFACTS_MAX_BODY_SIZE` | `1088M` | The ceiling for every request body. |
| `QITS_ARTIFACTS_STARTUP_SEED_ENABLED` | `true` | Make the ten hosted repositories at start. |
| `QITS_ARTIFACTS_ACCESS_LOG_FILE` | none | One line per request: `<METHOD> <URI> <status>`. |
| `QITS_ARTIFACTS_DB_RETRY_DEADLINE` | `15s` | How long a statement waits for a database that is away. |
| `QITS_EVENTSTREAM_ENABLED`, `QITS_EVENTS_URL` | on, from the domain | The event bus. |
| `QITS_TELEMETRY_ENDPOINT` | none | Logs, traces and metrics go here. Without it the service logs nothing. |

The per-family size caps are in `internal/config` (`Limits`).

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

The application name (`qits-artifacts-goservice`), the host (`registry-go`) and the artifact names
in `.config/qits/` are for the time beside the Java service. They are decided again at the cutover.
