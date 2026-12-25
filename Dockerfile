FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS build

ARG TARGETOS
ARG TARGETARCH

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN GOOS=$TARGETOS GOARCH=$TARGETARCH CGO_ENABLED=0 \
    go build -trimpath -ldflags="-s -w" -o /out/frigate-tier ./cmd/frigate-tier

FROM alpine:3.21

LABEL org.opencontainers.image.title="frigate-tier" \
      org.opencontainers.image.description="Move old Frigate recording segments to slower storage and keep them playable." \
      org.opencontainers.image.source="https://github.com/Booyaka101/frigate-tier" \
      org.opencontainers.image.licenses="AGPL-3.0-or-later"

RUN apk add --no-cache ca-certificates tzdata
COPY --from=build /out/frigate-tier /usr/local/bin/frigate-tier
COPY docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh
RUN chmod +x /usr/local/bin/docker-entrypoint.sh

# Runs as root so it can write to the same bind mounts Frigate writes to.
ENV FRIGATE_TIER_DB=/config/frigate.db \
    FRIGATE_TIER_HOT=/media/frigate/recordings \
    FRIGATE_TIER_OLDER_THAN=3d \
    FRIGATE_TIER_INTERVAL=3600

ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]
