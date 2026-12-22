ARG VERSION=dev

FROM golang:1.26.12-bookworm@sha256:3b99e9aac875be108f84977411858dff8155b1ee26f154a4c025139f7b3353ff AS root-deps
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

# Keep runtime binary build inputs isolated. In particular, embedded web assets
# are only inputs to runnerhubd, so a UI-only change does not invalidate the
# agent or standalone deployer build cache.
FROM root-deps AS control-build
ARG VERSION
COPY internal/ ./internal/
COPY cmd/runnerhubd/ ./cmd/runnerhubd/
COPY migrations/ ./migrations/
COPY web/ ./web/
COPY deploy/docker/third-party-notices.sh /usr/local/bin/third-party-notices
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/runnerhubd ./cmd/runnerhubd && \
    sh /usr/local/bin/third-party-notices ./cmd/runnerhubd > /out/THIRD_PARTY_NOTICES

FROM root-deps AS agent-build
ARG VERSION
COPY internal/ ./internal/
COPY cmd/runnerhub-agent/ ./cmd/runnerhub-agent/
COPY deploy/docker/third-party-notices.sh /usr/local/bin/third-party-notices
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/runnerhub-agent ./cmd/runnerhub-agent && \
    sh /usr/local/bin/third-party-notices ./cmd/runnerhub-agent > /out/THIRD_PARTY_NOTICES

FROM root-deps AS updater-build
ARG VERSION
COPY internal/ ./internal/
COPY cmd/runnerhub-agent-updater/ ./cmd/runnerhub-agent-updater/
COPY deploy/docker/third-party-notices.sh /usr/local/bin/third-party-notices
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/runnerhub-agent-updater ./cmd/runnerhub-agent-updater && \
    sh /usr/local/bin/third-party-notices ./cmd/runnerhub-agent-updater > /out/THIRD_PARTY_NOTICES

FROM root-deps AS deployer-build
ARG VERSION
COPY internal/ ./internal/
COPY cmd/runnerhub-deployer/ ./cmd/runnerhub-deployer/
COPY deploy/docker/third-party-notices.sh /usr/local/bin/third-party-notices
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/runnerhub-deployer ./cmd/runnerhub-deployer && \
    sh /usr/local/bin/third-party-notices ./cmd/runnerhub-deployer > /out/THIRD_PARTY_NOTICES

FROM golang:1.27.5-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f AS scaleset-build
WORKDIR /src
COPY scaleset/go.mod scaleset/go.sum ./
RUN go mod download
COPY scaleset/ .
COPY deploy/docker/third-party-notices.sh /usr/local/bin/third-party-notices
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/runnerhub-scaleset ./cmd/runnerhub-scaleset && \
    sh /usr/local/bin/third-party-notices ./cmd/runnerhub-scaleset > /out/THIRD_PARTY_NOTICES

# Keep the non-root service identity stable across image/base-package updates so
# persistent bind mounts do not become unreadable when Debian's automatic
# system-user allocation changes. 10001 is reserved for RunnerHub containers.
FROM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e AS control
LABEL org.opencontainers.image.licenses="AGPL-3.0-only"
COPY LICENSE deploy/docker/SOURCES /usr/share/doc/runnerhub/
COPY --from=control-build /out/THIRD_PARTY_NOTICES /usr/share/doc/runnerhub/THIRD_PARTY_NOTICES
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl openssh-client sshpass util-linux && rm -rf /var/lib/apt/lists/* && \
    groupadd --gid 10001 runnerhub && useradd --uid 10001 --gid runnerhub --home-dir /nonexistent --shell /usr/sbin/nologin --no-create-home runnerhub && \
    mkdir -p /data && chown runnerhub:runnerhub /data
COPY --from=control-build /out/runnerhubd /usr/local/bin/runnerhubd
COPY deploy/docker/secret-file.sh /usr/local/lib/runnerhub/secret-file.sh
COPY deploy/docker/control-entrypoint.sh /usr/local/bin/runnerhub-control-entrypoint
COPY deploy/docker/runnerhub-setup-link /usr/local/bin/runnerhub-setup-link
COPY deploy/docker/runnerhub-restore /usr/local/bin/runnerhub-restore
RUN chmod 0755 /usr/local/bin/runnerhub-control-entrypoint /usr/local/bin/runnerhub-setup-link /usr/local/bin/runnerhub-restore
VOLUME ["/data"]
ENTRYPOINT ["/usr/local/bin/runnerhub-control-entrypoint"]

# Keep the deployment authority outside the main RunnerHub app so RunnerHub can
# safely redeploy itself without terminating the coordinator performing the update.
FROM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e AS deployer
LABEL org.opencontainers.image.licenses="AGPL-3.0-only"
COPY LICENSE deploy/docker/SOURCES /usr/share/doc/runnerhub/
COPY --from=deployer-build /out/THIRD_PARTY_NOTICES /usr/share/doc/runnerhub/THIRD_PARTY_NOTICES
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl && rm -rf /var/lib/apt/lists/* && \
    groupadd --gid 10001 runnerhub && useradd --uid 10001 --gid runnerhub --home-dir /nonexistent --shell /usr/sbin/nologin --no-create-home runnerhub && \
    mkdir -p /data && chown runnerhub:runnerhub /data
COPY --from=deployer-build /out/runnerhub-deployer /usr/local/bin/runnerhub-deployer
USER runnerhub
VOLUME ["/data"]
ENTRYPOINT ["/usr/local/bin/runnerhub-deployer"]

# The docker:cli image has no licences for the programs it adds to Alpine, so
# collect them for the versions it holds. The stage names the build platform
# because the versions are the same on every platform.
FROM --platform=$BUILDPLATFORM docker:29.8.1-cli@sha256:018edbc908e08fcc9dbf029c812c34251e9b4719e6f71ca0e5eae2a987d014ca AS docker-cli-versions
RUN { printf 'github.com/docker/cli v%s+incompatible ./cmd/docker /usr/local/bin/docker\n' "$(docker version --format '{{.Client.Version}}' 2>/dev/null)"; \
      printf 'github.com/docker/buildx %s ./cmd/buildx /usr/local/libexec/docker/cli-plugins/docker-buildx\n' "$(docker buildx version | awk '{print $2}')"; \
      printf 'github.com/docker/compose/v5 v%s ./cmd /usr/local/libexec/docker/cli-plugins/docker-compose\n' "$(docker compose version --short)"; } > /versions

FROM --platform=$BUILDPLATFORM root-deps AS docker-cli-notices
COPY deploy/docker/third-party-notices.sh deploy/docker/docker-cli-notices.sh /usr/local/lib/notices/
COPY --from=docker-cli-versions /versions /versions
COPY --from=docker-cli-versions /usr/local/bin/docker /usr/local/bin/docker
COPY --from=docker-cli-versions /usr/local/libexec/docker/cli-plugins/ /usr/local/libexec/docker/cli-plugins/
RUN mkdir -p /out && sh /usr/local/lib/notices/docker-cli-notices.sh /versions > /out/DOCKER_CLI_NOTICES

# The agent talks to the host Docker daemon through /var/run/docker.sock.
# Use Docker's maintained CLI image so the client API keeps pace with current
# Docker Engine releases instead of Debian Bookworm's older docker.io client.
FROM docker:29.8.1-cli@sha256:018edbc908e08fcc9dbf029c812c34251e9b4719e6f71ca0e5eae2a987d014ca AS agent
LABEL org.opencontainers.image.licenses="AGPL-3.0-only"
COPY LICENSE deploy/docker/SOURCES /usr/share/doc/runnerhub/
COPY --from=agent-build /out/THIRD_PARTY_NOTICES /usr/share/doc/runnerhub/THIRD_PARTY_NOTICES
COPY --from=docker-cli-notices /out/DOCKER_CLI_NOTICES /usr/share/doc/runnerhub/DOCKER_CLI_NOTICES
RUN apk add --no-cache ca-certificates
COPY --from=agent-build /out/runnerhub-agent /usr/local/bin/runnerhub-agent
COPY deploy/docker/secret-file.sh /usr/local/lib/runnerhub/secret-file.sh
COPY deploy/docker/agent-entrypoint.sh /usr/local/bin/runnerhub-agent-entrypoint
RUN chmod 0755 /usr/local/bin/runnerhub-agent-entrypoint
ENTRYPOINT ["/usr/local/bin/runnerhub-agent-entrypoint"]

# Run the update coordinator separately from the container it replaces.
# Never mount the host filesystem except the agent's persistent credential
# directory (read only); the updater controls only the Docker socket.
FROM docker:29.8.1-cli@sha256:018edbc908e08fcc9dbf029c812c34251e9b4719e6f71ca0e5eae2a987d014ca AS updater
LABEL org.opencontainers.image.licenses="AGPL-3.0-only"
COPY LICENSE deploy/docker/SOURCES /usr/share/doc/runnerhub/
COPY --from=updater-build /out/THIRD_PARTY_NOTICES /usr/share/doc/runnerhub/THIRD_PARTY_NOTICES
COPY --from=docker-cli-notices /out/DOCKER_CLI_NOTICES /usr/share/doc/runnerhub/DOCKER_CLI_NOTICES
RUN apk add --no-cache ca-certificates
COPY --from=updater-build /out/runnerhub-agent-updater /usr/local/bin/runnerhub-agent-updater
ENTRYPOINT ["/usr/local/bin/runnerhub-agent-updater"]

FROM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e AS bootstrap
LABEL org.opencontainers.image.licenses="AGPL-3.0-only"
COPY LICENSE deploy/docker/SOURCES /usr/share/doc/runnerhub/
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl jq openssl && rm -rf /var/lib/apt/lists/*
COPY deploy/docker/secret-file.sh /usr/local/lib/runnerhub/secret-file.sh
COPY deploy/docker/bootstrap-entrypoint.sh /usr/local/bin/runnerhub-bootstrap
COPY deploy/docker/init-secrets.sh /usr/local/bin/runnerhub-init-secrets
RUN chmod 0755 /usr/local/bin/runnerhub-bootstrap /usr/local/bin/runnerhub-init-secrets
ENTRYPOINT ["/usr/local/bin/runnerhub-bootstrap"]

FROM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e AS scaleset
LABEL org.opencontainers.image.licenses="AGPL-3.0-only"
COPY LICENSE deploy/docker/SOURCES /usr/share/doc/runnerhub/
COPY --from=scaleset-build /out/THIRD_PARTY_NOTICES /usr/share/doc/runnerhub/THIRD_PARTY_NOTICES
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates util-linux && rm -rf /var/lib/apt/lists/* && \
    groupadd --gid 10001 runnerhub && useradd --uid 10001 --gid runnerhub --home-dir /nonexistent --shell /usr/sbin/nologin --no-create-home runnerhub
COPY --from=scaleset-build /out/runnerhub-scaleset /usr/local/bin/runnerhub-scaleset
COPY deploy/docker/secret-file.sh /usr/local/lib/runnerhub/secret-file.sh
COPY deploy/docker/scaleset-entrypoint.sh /usr/local/bin/runnerhub-scaleset-entrypoint
RUN chmod 0755 /usr/local/bin/runnerhub-scaleset-entrypoint
ENTRYPOINT ["/usr/local/bin/runnerhub-scaleset-entrypoint"]
