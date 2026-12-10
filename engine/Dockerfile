# syntax=docker/dockerfile:1
# Build context: engine/ (docker build -f engine/Dockerfile engine)

# Keep in step with the toolchain directive in go.mod (CI reads it from there).
FROM golang:1.26.12-alpine AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOTOOLCHAIN=local
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    go build -trimpath -ldflags="-s -w" -o /out/chokepoint ./cmd/chokepoint && \
    go build -trimpath -ldflags="-s -w" -o /out/upstream ./cmd/upstream

# Load driver for benchmarks only (docker build --target bench); kept out of
# the runtime image below.
FROM build AS build-bench
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    go build -trimpath -ldflags="-s -w" -o /out/bench ./cmd/bench

FROM alpine:3.22 AS bench
RUN addgroup -S chokepoint && adduser -S -G chokepoint -H -s /sbin/nologin chokepoint
COPY --from=build-bench /out/bench /usr/local/bin/
USER chokepoint
ENTRYPOINT ["/usr/local/bin/bench"]

# Alpine keeps busybox wget available for container healthchecks; both binaries
# also accept -healthcheck <url> for shell-less probes.
# Runtime image (the default target): proxy and demo upstream only.
FROM alpine:3.22 AS runtime
# /var/lib/chokepoint holds the optional capture database; a named volume
# mounted there inherits the ownership set here.
RUN addgroup -S chokepoint && adduser -S -G chokepoint -H -s /sbin/nologin chokepoint && \
    install -d -o chokepoint -g chokepoint -m 0750 /var/lib/chokepoint
COPY --from=build /out/chokepoint /out/upstream /usr/local/bin/
USER chokepoint
EXPOSE 8080 8081 9001 9002 9003 9004 9005
ENTRYPOINT []
CMD ["/usr/local/bin/chokepoint"]
