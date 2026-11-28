# syntax=docker/dockerfile:1
ARG BUILD_IMAGE=golang:alpine
ARG RUNTIME_IMAGE=alpine:latest

FROM ${BUILD_IMAGE} AS build
WORKDIR /src

COPY go.mod go.sum* ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/boatmon .

FROM ${RUNTIME_IMAGE}
WORKDIR /app

RUN (command -v apk >/dev/null 2>&1 && apk add --no-cache ca-certificates tzdata wget) || true && \
    (addgroup -g 10001 -S boatmon 2>/dev/null || true) && \
    (adduser -u 10001 -S -G boatmon -h /app boatmon 2>/dev/null || true) && \
    mkdir -p /app/data && chown -R 10001:10001 /app

COPY --from=build /out/boatmon /app/boatmon
COPY --chown=10001:10001 public/ /app/public/
COPY --chown=10001:10001 .semver /app/.semver

ENV PORT=80 \
    DATA_DIR=/app/data \
    PUBLIC_DIR=/app/public

USER 10001:10001
EXPOSE 80

HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
  CMD wget -qO- http://127.0.0.1:${PORT:-80}/healthz >/dev/null || exit 1

ENTRYPOINT ["/app/boatmon"]
