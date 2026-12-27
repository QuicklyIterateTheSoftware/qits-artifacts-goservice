# qits-artifacts-goservice: one static Go binary on UBI minimal.
#
# Build from the repository root:
#
#     docker build -f docker/Dockerfile --build-arg QITS_DOMAIN=<domain> \
#       --secret id=qits-client-id,src=<file> --secret id=qits-client-secret,src=<file> .
#
# MODULES COME THROUGH THE PLATFORM, never from proxy.golang.org: GOPROXY is the platform
# registry's hosted modules, then qits-artifacts' cache of proxy.golang.org, then off. The go-service
# recipe passes GOPROXY and GONOSUMDB as build args; without them both are derived from
# QITS_DOMAIN. The host is gated: the RUN that downloads turns the two secrets into a netrc
# (login = id, password = secret). The modules lie in a cache mount all
# Go images share, never in a layer, and the same RUN builds, with GOPROXY=off.

ARG QITS_DOMAIN=wohlben.eu

# --- build: the static binary -----------------------------------------------------------------
FROM registry.qits.${QITS_DOMAIN}/hub/library/golang:1.27 AS build
ARG QITS_DOMAIN
ARG GOPROXY
ARG GONOSUMDB
ENV CGO_ENABLED=0 GOTOOLCHAIN=local
WORKDIR /src
COPY . .
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    --mount=type=secret,id=qits-client-id \
    --mount=type=secret,id=qits-client-secret \
    set -eu; \
    GOPROXY="${GOPROXY:-https://registry.qits.$QITS_DOMAIN/artifacts/go/go,https://registry.qits.$QITS_DOMAIN/artifacts/go/golang,off}"; \
    GONOSUMDB="${GONOSUMDB:-qits.$QITS_DOMAIN}"; \
    export GOPROXY GONOSUMDB; \
    id="$(cat /run/secrets/qits-client-id 2>/dev/null || true)"; \
    secret="$(cat /run/secrets/qits-client-secret 2>/dev/null || true)"; \
    if [ -n "$secret" ]; then \
      NETRC=/tmp/qits-netrc; export NETRC; \
      (umask 077; printf 'machine registry.qits.%s login %s password %s\n' \
        "$QITS_DOMAIN" "$id" "$secret" > "$NETRC"); \
    fi; \
    status=0; \
    go mod download || status=$?; \
    rm -f /tmp/qits-netrc; \
    [ "$status" = 0 ] || exit "$status"; \
    GOPROXY=off go build -trimpath -ldflags '-s -w' -o /out/qits-artifacts-goservice .

# --- runtime ------------------------------------------------------------------------------------
FROM registry.qits.${QITS_DOMAIN}/redhat/ubi9/ubi-minimal:9.6
WORKDIR /work

# Nothing to install: the binary is static, and curl-minimal is already there for the deployer's
# health check (curl http://localhost:8080/artifacts/q/health/ready, inside the container).
RUN curl --version >/dev/null

COPY --from=build --chown=1001:root /out/qits-artifacts-goservice /work/qits-artifacts-goservice

# The mount point of the artifacts volume, created here so it is OWNED by the user the service
# runs as: docker seeds a fresh named volume from the image's directory at the mount path,
# ownership included. Uploads are staged in /data/.tmp, on the volume, never in /tmp.
RUN mkdir -p /data && chown 1001:root /data && chmod 0770 /data

ENV QITS_ARTIFACTS_DATA_DIR=/data HOME=/tmp
# 443: TLS of its own when the deployer hands over a certificate (`tls: wildcard`, qits-3260).
# uid 1001 binds it: Docker sets net.ipv4.ip_unprivileged_port_start=0 in a container.
EXPOSE 8080 443
USER 1001
ENTRYPOINT ["/work/qits-artifacts-goservice"]
