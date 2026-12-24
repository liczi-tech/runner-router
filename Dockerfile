# syntax=docker/dockerfile:1
#
# runner-router: a static Go binary on distroless, non-root, no shell.
#
# Multi-platform without emulation: the build stages run on the builder's own platform and
# cross-compile for each target (TARGETOS/TARGETARCH). The tests run once, in their own stage,
# so an image only exists if they passed.
#
#   docker buildx build --platform linux/amd64,linux/arm64 -t runner-router:dev .
#
# Standard library only (no go.sum): Dependabot watches the two base images below.

FROM --platform=$BUILDPLATFORM golang:1.27.5-trixie@sha256:9e90ede802d84ae4c908cea5ebd9751386bd5c925d94e51c45b38844341e4e50 AS test
WORKDIR /src
COPY go.mod ./
COPY *.go ./
RUN go vet ./... && go test -count=1 ./...

FROM test AS build
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath \
        -ldflags "-s -w -X main.version=${VERSION}" -o /out/runner-router .

# Static, no shell, runs as uid 65532; ships the CA bundle api.github.com needs.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
ARG VERSION=dev
LABEL org.opencontainers.image.title="runner-router" \
      org.opencontainers.image.description="Routes GitHub Actions runs across an ordered list of runner pools by keeping one organization variable pointed at the first pool with free slots." \
      org.opencontainers.image.source="https://github.com/liczi-tech/runner-router" \
      org.opencontainers.image.documentation="https://github.com/liczi-tech/runner-router#readme" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.vendor="Liczi Tech sp. z o.o." \
      org.opencontainers.image.version="${VERSION}"
COPY --from=build /out/runner-router /runner-router
USER 65532:65532
EXPOSE 8080
# No shell or curl in the image: the binary probes its own /healthz on LISTEN_ADDR.
HEALTHCHECK --interval=30s --timeout=6s --start-period=30s --retries=3 CMD ["/runner-router", "-healthcheck"]
ENTRYPOINT ["/runner-router"]
