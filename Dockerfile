FROM --platform=$BUILDPLATFORM golang:1.27 AS build
# Runs on the build machine and cross-compiles for the target platform,
# so an arm64 image builds without emulation.
ARG TARGETOS
ARG TARGETARCH
ENV GOOS=$TARGETOS GOARCH=$TARGETARCH
ARG COMMIT_HASH=dev

RUN useradd -u 10001 dimo

WORKDIR /go/src/github.com/DIMO-Network/fleet-tenancy-api/
COPY . /go/src/github.com/DIMO-Network/fleet-tenancy-api/

ENV CGO_ENABLED=0
ENV GOOS=linux

RUN go mod download
RUN make build COMMIT=${COMMIT_HASH}

# busybox, not distroless, and the shell is the reason.
#
# The chart's CronJobs run their `script` under /bin/sh, and so do the Job
# manifests in docs/ (the backfill among them). A distroless image has no
# shell, which leaves none of them a way to run. (The linkerd proxy no longer
# needs a manual wget shutdown: since Linkerd edge-26.12.3 on 2026-12-13 it is a
# native sidecar, which kubelet stops when the main container exits. Meshing is
# still required: identity-api authorises on mesh identity and returns 403 to an
# unmeshed caller.)
#
# The trade is a shell in the image. That is the standing org trade-off, matching
# kaufmann-oracle and fleet-lite-app, and consistency is worth more here than a
# smaller attack surface on a service with no ingress.
FROM busybox AS package

LABEL maintainer="DIMO <hello@dimo.zone>"

WORKDIR /

COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /etc/passwd /etc/passwd
COPY --from=build /go/src/github.com/DIMO-Network/fleet-tenancy-api/target/bin/fleet-tenancy-api .
COPY --from=build /go/src/github.com/DIMO-Network/fleet-tenancy-api/internal/db/migrations /internal/db/migrations

USER dimo

EXPOSE 8084
EXPOSE 8085

CMD ["/fleet-tenancy-api"]
