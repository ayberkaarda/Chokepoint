# syntax=docker/dockerfile:1
# Build context: engine/ (docker build -f engine/Dockerfile engine)

# Keep in step with the toolchain directive in go.mod (CI reads it from there).
FROM golang:1.24.13-alpine AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOTOOLCHAIN=local
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    go build -trimpath -ldflags="-s -w" -o /out/chokepoint ./cmd/chokepoint && \
    go build -trimpath -ldflags="-s -w" -o /out/upstream ./cmd/upstream

# Alpine keeps busybox wget available for container healthchecks; both binaries
# also accept -healthcheck <url> for shell-less probes.
FROM alpine:3.22
RUN addgroup -S chokepoint && adduser -S -G chokepoint -H -s /sbin/nologin chokepoint
COPY --from=build /out/chokepoint /out/upstream /usr/local/bin/
USER chokepoint
EXPOSE 8080 8081 9001 9002 9003 9004
ENTRYPOINT []
CMD ["/usr/local/bin/chokepoint"]
