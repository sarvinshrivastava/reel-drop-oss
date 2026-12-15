# reel-drop (Go service). Build: a static binary; the dashboards are embedded with go:embed.
# Pure-Go SQLite, no cgo.
FROM golang:1.27.5-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS build
WORKDIR /src/go
COPY go/go.mod go/go.sum ./
RUN go mod download
COPY go/ ./
ARG GIT_SHA=dev
ARG PKG=./cmd/reeldrop
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${GIT_SHA}" -o /reeldrop "${PKG}"

# Run: ffprobe/ffmpeg pre-validate reel specs and cut cover frames (8.1.x, pinned by the CI ffprobe
# check); CA certs for Graph, ntfy and the vault; tzdata. busybox wget serves the compose healthcheck.
# Root, so the existing root-owned volume needs no chown and a rollback to an earlier image sees the same
# ownership. Running as a non-root user later needs a one-off chown of the volume first.
FROM alpine:3.24@sha256:71e9b7bae160ba167fa17414401b94cbcdaf3c32feeab9298bd794a2a0614c35
RUN apk add --no-cache ffmpeg ca-certificates tzdata
COPY --from=build /reeldrop /usr/local/bin/reeldrop
ENV PORT=3000
EXPOSE 3000
ENTRYPOINT ["reeldrop"]
CMD ["serve"]
