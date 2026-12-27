# qits-artifacts-goservice

The platform's artifact registry, in Go. It replaced the Java `qits-artifacts-service`, which is retired (qits-3560).

- Artifact bytes are files on one private volume, `/data`.
- Postgres holds metadata only.
- The wire surface is the Java service's: Maven, npm, Go modules, OCI images, docs, SBOMs, daemon
  binaries, CI blobs, the explorer API. `docs/openapi.yml` is the Java API document, plus what
  this service added: the inventories and the Android package store (`/artifacts/apk`, qits-4176).
- PyPI through a cache (`internal/pypi`, qits-4723): `pip install --index-url
  https://registry.qits.<domain>/artifacts/pypi/pypi/simple`. As every read it needs a credential.
  pip takes it from a netrc: a platform JWT is the password of the user `oauth2`. Without one, pip
  gets the redirect to the login page, not a 401, because it accepts HTML too.
- Hugging Face models through a cache (`internal/huggingface`, qits-4723):
  `HF_ENDPOINT=https://registry.qits.<domain>/artifacts/huggingface/hf`, and a platform JWT as
  `HF_TOKEN`. The eviction keeps the models in `QITS_MIRROR_EVICTION_HUGGINGFACE_PINS`
  (`<namespace>/<name>@<commit>`, separated by commas); the default is what qits-stt uses.
- A package name belongs to the repository that released its newest version (qits-5191, qits-5196): the
  names of daemons, container images, npm packages, Go modules, Maven packages and apks. A release of
  another repository gets `403` with the owner's name, before its package is stored
  (`releaseorigin.MayPublish`). It guards against a mistake in a `release.yml`.
  The owner is read from the recorded releases (`release_origin`) by the repository's id, so a rename
  changes nothing. **To hand a name over, archive the owner:** the next repository that releases the name
  takes it. A name without a recorded release is free, and so is one whose record has no repository id.
  A name goes from one repository in use to another only with a migration that clears the
  `repository_id` of its newest `release_origin` row. The same is needed for a name whose owner was
  deleted without being archived first.
  An image is refused at its version tag (`2026.1224.171148`): the blobs come before it and name no tag,
  so they are stored, belong to no image, and go with the next sweep. Any other tag, and a push by digest,
  is no release and is not checked. Docs, SBOMs and CI blobs are not checked.
- The public prefixes below are answered at two public entries at once (qits-5347): qits-public,
  `https://public.qits.<domain>` (`.config/qits/public.yml`), and the public ingress,
  `https://<project>.public.<domain>:8443` (`.config/qits/endpoints.yml`). Paths, access and handler
  are the same (`main.go` `startPublicClaim`). The `url` of a public `latest.json` names the host and
  port of the request, because installed clients refuse a download from another one. `public.yml`
  goes once port 443 is switched to the public ingress.
- One public prefix on qits-public, `https://public.qits.<domain>/artifacts/public/apk`: the
  newest APK of a name (`<name>/latest`) and what it is (`<name>/latest.json`), anonymously
  (`.config/qits/public.yml`, `internal/apk/public.go`). Open on purpose (`access: open`): the
  app holds nothing that needs protecting (owner, 2026-12-25, qits-5277).
- The same two on the inside, for any signed-in person (qits-5197, `internal/apk/latest.go`): a phone
  that has joined updates its app over the tunnel. `GET`/`HEAD
  https://registry.qits.<domain>/artifacts/apk/<name>/latest` serves the newest version's bytes with
  the headers of `/artifacts/apk/<name>/<version>` (ETag the sha256, `Content-Length`, the two
  `X-Artifacts-Apk-*` headers) and `Cache-Control: private, no-cache`; `<name>/latest.json` answers
  `{name, version, versionCode, sha256, sizeBytes, certificateSha256, url}`, `url` naming that
  `/latest` on this host. A name with no version is 404.
  Who reads: a bearer with `qits:user` (named for the person role qits-idp does not issue yet: every
  person holds `qits:admin` today) or a read role (`qits:admin`, `qits:agent`, `qits:system`,
  `qits:ci-run`); or, with no credential at all, a live browser session. A bearer without one of those
  roles gets 403; a request with no credential and no live session gets 401. The `qits-session` cookie opens exactly these two paths
  (`ingress.SessionPatterns`), so the landing app's `<a href>` works for a signed-in browser: idp
  sets the cookie with `Domain=qits.<domain>`, which the browser sends to `registry.qits.<domain>`. It
  does not open `<name>/<version>`, the explorer API or any other kind, and those keep their roles.
  Reading only: no list, no write (the cookie opens `GET` and `HEAD` there and nothing else, at the
  gate). No token goes in a link.
  **How long a session stays good here:** qits-integrations-golib's `auth.SessionGate` keeps a confirmed
  session for a while, so a session revoked at the idp still opens these two paths for up to 30 s, and
  while the idp cannot be reached for up to 90 s after its last confirmation. A session the idp never
  confirmed is refused at once. Accepted for these two paths: they hand out the app, which holds no
  secret (desk, qits-5197).
  **The way back in:** a phone whose sign-in an old app broke gets no update here. It gets the newest
  app from the public prefix above with a new invitation, whose key opens it.
- A second public prefix, `https://public.qits.<domain>/artifacts/public/cli` (qits-4236). Its
  `/artifacts/public/cli/qits` is a claim of its own that answers only to a live download key
  (qits-5197, `access: key`); the rest (nodes-join, nodes-agent-*) is open on purpose (`access: open`;
  owner, 2026-12-25, nodes-3: they hold no secret, and the join itself needs the token): the
  daemons of the list `publicFiles` and nothing else (`internal/daemons/public.go`). GET and HEAD only:
  `/artifacts/public/cli/qits/latest` streams the newest version of the daemon
  `qits-platform-access-cli` (`application/octet-stream`, `Content-Disposition: attachment;
  filename="qits"`, `Cache-Control: no-cache`), and `/artifacts/public/cli/qits/latest.json` answers
  `{name, artifact, version, sha256, sizeBytes, url}`. The names are a list in code, not a setting:
  `qits` (the daemon `qits-platform-access-cli`), and for a machine that becomes a node (qits-4986)
  `nodes-join`, `nodes-agent-linux-amd64` and `nodes-agent-linux-arm64`, which nodes-control-goservice
  releases. Those three have explicit versions too, `<name>/<version>` and `<name>/<version>.json`
  (`Cache-Control: public, max-age=31536000, immutable`), and their `latest.json` names the `url` of
  that version, so the script and the program of one release fit while a newer one comes. The cleanup
  keeps at least the newest two versions, so an older address can end. Any other name, an explicit
  version of `qits` and any other method answer 404. qits-public caps a request at 5 minutes. Measured on 2026-12-19 (version 2026.1219.191039): the
  binary is 46,073,000 bytes, and a download through the public host took 10.9 s (about 4.2 MB/s), so
  the cap only bites below about 150 KB/s.
- A third public prefix, `https://public.qits.<domain>/artifacts/public/companion` (qits-2749), answering
  only to a live download key (qits-5197, `access: key`): the
  network-access companion image, so a workstation joining with `qits onboarding` (no tunnel, no
  session) can `docker load` it (`internal/oci/public.go`). The companion is the image
  `qits/qits-network-access-goservice`, run with its companion entrypoint; that one image is the only
  public one, a constant in code. GET and HEAD only: `/artifacts/public/companion/latest` streams the
  newest release tag of it (`<year>.<month><day>.<time>` by number; `latest` and commit tags are no
  release) as `application/x-tar` (`Content-Disposition: attachment;
  filename="qits-network-access-goservice-<version>.tar"`, `Cache-Control: no-cache`), and
  `/artifacts/public/companion/latest.json` answers `{name, image, version, reference, sha256,
  sizeBytes, url}`. The tar is both a docker-archive (`manifest.json` with `RepoTags: [reference]`)
  and an OCI image layout, of the linux/amd64 image when the tag names an index; the layers are the
  store's compressed blobs, streamed, with every mtime 0, so the bytes are the same on every request
  and match `sha256` and `sizeBytes`. The sha256 is summed once per release and process (one pass
  over the blobs, kept in memory by manifest digest). Any other path and any other method answer 404.

**State:** every family is built: the wire surfaces, the explorer, the GC and the purge.
`AGENTS.md` is the map of the code.

## The docs pages

`/docs` shows the docs bundles as web pages (`internal/docs/pages.go`). It took over from the Java
service qits-docs (qits-4628). qits-landing-app's docs reader frames it.

| Path | Answer |
| --- | --- |
| `/docs/<site>/-/<version>` | `302` to the same path with a slash, so that the bundle's relative links work |
| `/docs/<site>/-/<version>/` | `index.html` |
| `/docs/<site>/-/<version>/<path>` | that file |
| `/docs/api/sites`, `/docs/api/versions?site=[&branch=]`, `/docs/api/version?site=&version=` | the catalog as JSON |

- An `index.html` is revalidated, every other file is immutable, everything else is `no-store`.
- Errors are plain text. What is not published is `404`; a store that cannot answer is `500`.
- Any valid credential reads. A browser session does too, because a frame sends only the cookie. A
  frame without a session goes to the login.
- A bundle's scripts run on this host with the viewer's session. That is accepted: only the
  platform's own pipelines publish bundles (owner decision, qits-4628).
- `/artifacts/docs` could not do this: there the version path without a slash is the JSON document
  that the store's clients read, and its `index.html` is immutable.

`docs/guides/` holds the platform's guides, published as `@guides/qits-platform`. One file is one page.

### Taking over from qits-docs (qits-4628)

1. **Release this service.** Nothing else changes: qits-docs still answers on `docs.qits.<domain>`.
   Check, with a site and version from `qits artifacts docs versions --site <site>`:
   `https://registry.qits.<domain>/docs/<site>/-/<version>/` shows the page in a signed-in browser,
   and its scripts load.
2. **Release qits-landing-app**, and check a Storybook site in its docs reader. The frame's address
   must start with `https://registry.qits.<domain>/docs/`.
3. **Retire qits-docs.** Its name `docs.qits.<domain>` goes with it, and nothing redirects from it. A
   browser tab opened before step 2 frames the old address until it is loaded again.

To go back before step 3, release qits-landing-app with the old address: qits-docs still runs and
both read the same store. After step 3, deploy qits-docs again first. It keeps no data of its own.

## The volume

    /data/<type>/<repository>/...    each client's own layout
    /data/maven/<repo>/<group path>/<artifact>/<version>/<file>
    /data/npm/<repo>/<package>/-/<tarball>
    /data/go/<repo>/<module>/@v/<version>.{info,mod,zip}
    /data/docs/..., /data/sboms/..., /data/daemons/..., /data/blobs/<ci-* repo>/...
    /data/apk/<repo>/<name>/<name>-<version>.apk
    /data/oci/                       the OCI digest store (CNCF distribution's filesystem driver)
    /data/.tmp/                      uploads in progress

An upload streams to a temp file in `/data/.tmp` while it is hashed. Then it is checked, fsynced
and moved into place, so a half-written file is never visible. Temp files left by a crash are
removed at start and every hour, once they are older than `QITS_ARTIFACTS_TEMP_MAX_AGE`.

A docs version can also be published from a list of files that `ci-baselines` holds (qits-5507):

    PUT /artifacts/docs/docs/<site>/-/<version>      Content-Type: application/json
    {"files":[{"path":"a/b.html","sha256":"<64 hex>","size":123}]}

Each file is then a hard link to its blob, so no byte is copied, and deleting the blob or the version
leaves the other. Sizes in reports count such a file under both names. If a blob is missing, the
answer is `422` with `{"message":...,"missing":["<64 hex>"]}` and nothing is published.

Two processes write the volume during every deploy (`update_order: start-first`). The row in
Postgres decides which writer wins a path.

## The retired Java service

The Java service is gone. Its files were copied here before it was switched off; rows copied from it
carry the source `upstream`. A read that misses here is a miss: nothing is asked elsewhere.

## Settings

The service refuses to start when one of the first five is missing. There is no mode without
authentication.

| Setting | Default | Meaning |
|---|---|---|
| `QITS_RESOURCE_DB_URL` | required | The metadata database. |
| `QITS_RESOURCE_EVENTSTREAM_URL` | required | The event library's own database. |
| `QITS_RESOURCE_IDP_CLIENT_ID`, `..._SECRET` | required | The service's idp client. |
| `QITS_DOMAIN` | required | The platform domain. |
| `QITS_GO_MODULE_PREFIX` | `qits.<QITS_DOMAIN>` | The prefix of the platform's own Go modules, as the sources' `go.mod` files carry it. Set it (the same in qits-release) on a platform whose domain is not the sources'. The hosted Go repository takes only modules under it; `golang` asks the upstream for none under it or under `qits.<QITS_DOMAIN>`. It must be `qits.` and a domain name; any other value, a blank one too, stops the start. The registry's address does not follow it. |
| `QITS_RESOURCE_IDP_URL` | from the domain | The idp. |
| `QITS_ARTIFACTS_DATA_DIR` | `/data` | The volume. |
| `QITS_ENVIRONMENT` | none | The environment name the deployer sets. |
| `QITS_HTTP_ADDR`, `QITS_HTTPS_ADDR` | `:8080`, `:443` | Listen addresses. |
| `QITS_TLS_CERT_FILE`, `QITS_TLS_KEY_FILE` | none | The deployer's certificate, to start from. Without it: 8080 only. One without the other, or a pair that does not load, stops the start. |
| `QITS_SERVED_HOSTS` | none | Names served on TLS. Another name gets `421`. A new certificate is taken when it covers one of them that the held one does not. |
| `QITS_RESOURCE_CERTIFICATE_SERIAL` | none | The serial of the deployer's certificate. |
| `QITS_CERTIFICATES_CLIENT_URL` | `https://<QITS_ENVIRONMENT>-qits-certificates:8443/certificates/api/public-certificate` | Where the service fetches a new certificate, with its own bearer. Tests only. |
| `QITS_CERTIFICATES_CLIENT_ALLOWED_HOSTS` | none | Further origins that may get the bearer. Tests only. |
| `QITS_INGRESS_TLS_ENABLED`, `QITS_INGRESS_CORS_ENABLED` | `true` | Switches for TLS and CORS. Neither turns the gate off. |
| `QITS_ARTIFACTS_UPLOAD_IDLE_TIMEOUT`, `..._DOWNLOAD_STALL_TIMEOUT` | `1m` | A client that stands still loses the connection. |
| `QITS_ARTIFACTS_TEMP_MAX_AGE` | `24h` | Age at which a leftover temp file is removed. |
| `QITS_ARTIFACTS_MAX_BODY_SIZE` | `2112M` | The ceiling for every request body. |
| `QITS_ARTIFACTS_STARTUP_SEED_ENABLED` | `true` | Make the eleven hosted repositories at start. |
| `QITS_ARTIFACTS_APK_MAX_SIZE` | `256M` | The largest Android package a publish takes. |
| `QITS_PUBLIC_CLAIM_ENABLED` | `true` | Register `/artifacts/public/apk`, `/artifacts/public/cli` and `/artifacts/public/companion` at qits-public (needs `QITS_DOMAIN`) and at the public ingress (needs the two variables below). `false` turns off both. A failure only logs and leaves the other entry running. |
| `QITS_PUBLIC_ENDPOINT_HOST`, `QITS_PUBLIC_ENDPOINT_PORT` | unset | The public host and port at the public ingress, handed over by the deployer for `.config/qits/endpoints.yml`. Unset: no registration there. |
| `QITS_ARTIFACTS_ACCESS_LOG_FILE` | none | One line per request: `<METHOD> <URI> <status>`. |
| `QITS_ARTIFACTS_DB_RETRY_DEADLINE` | `15s` | How long a statement waits for a database that is away. |
| `QITS_EVENTSTREAM_ENABLED`, `QITS_EVENTS_URL` | on, from the domain | The event bus. |
| `QITS_TELEMETRY_ENDPOINT` | `https://observability.qits.<domain>/observability/api/otel` | Logs, traces and metrics go here. Warnings, errors and a failed start also go to stderr (`docker logs`). With no endpoint, every log line goes to stderr. |

The per-family size caps are in `internal/config` (`Limits`).

Memory: process memory 40–55 MiB under 8 parallel 1 GiB transfers; the limit is 256m; killed at 64m.

## Who may call

Every request needs a credential, on 443 and on 8080. Only `/artifacts/q/health` and below is open.
`/v1` and below answer `404` to everybody: a `401` there makes skopeo report "can't talk to a V1
container registry" in place of the real error (qits-5117).

- Accepted: `Bearer <JWT>`, `Bearer qits_tok_...`, `Basic <any>:qits_tok_...`, `Basic oauth2:<JWT>`,
  `Basic <client id>:<client secret>`. The handler always sees `Bearer <JWT>`.
- `GET /token` is docker's token realm. The `401` on `/v2/` names it.
- The browser session cookie opens the API document, swagger-ui, the docs files and the docs pages
  for a read.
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

`docs/openapi.yml` is the source of the API under `/artifacts/api`: `internal/apigen`, its types and
routes, is generated from it and committed with it (qits-4859). After a change run

    go run qits.wohlben.eu/qits-integrations-golib/openapigen generate

The operations of the wire protocols are marked `x-qits-in-subtree`: a family's own handler serves
them. The release refuses stale code, and any route registered by hand that `openapigen.yaml` does
not name with a reason.

`sqlc generate` writes `internal/store` from `migrations/` and `internal/store/queries/`.
`sqlc diff` must be empty.

## Names

The application name (`qits-artifacts-goservice`) and the artifact names in `.config/qits/` are for
the time beside the Java service. They are decided again at the cutover. The host is `registry`,
which the Java service also claims until its release to `registry-java`; qits-dns gives the name to
qits-artifacts until then.
