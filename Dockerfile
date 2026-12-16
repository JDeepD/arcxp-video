# syntax=docker/dockerfile:1

# Build stage: static, CGO-free binary cross-compiled on the build platform.
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath \
      -ldflags "-s -w -X github.com/jdeepd/arcxp-video/cmd.Version=${VERSION}" \
      -o /out/arcxp-video .

# Runtime stage: ffmpeg for the lossless HLS -> MP4 remux, CA roots, timezones.
FROM alpine:3.21
LABEL org.opencontainers.image.source="https://github.com/JDeepD/arcxp-video" \
      org.opencontainers.image.description="Arc XP Video Center archival CLI (progressive MP4 + HLS with ffmpeg remux)"
RUN apk add --no-cache ffmpeg ca-certificates tzdata
COPY --from=build /out/arcxp-video /usr/local/bin/arcxp-video
# Mount the workspace (videos.db, .env, pool/, logs/, backups/) here.
WORKDIR /work
ENTRYPOINT ["arcxp-video"]
