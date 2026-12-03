# Multi-stage Dockerfile for running Lagrangian as a headless Linux always-on node.
FROM --platform=$BUILDPLATFORM node:22-alpine AS frontend-builder
WORKDIR /app/frontend
RUN npm install -g pnpm@10
COPY frontend/package.json frontend/pnpm-lock.yaml* frontend/pnpm-workspace.yaml ./
RUN pnpm install --frozen-lockfile || pnpm install
COPY frontend/ ./
RUN pnpm build

FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS go-builder
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=dev
ARG COMMIT=none
ARG BUILD_TIME=unknown
ENV GOTOOLCHAIN=auto
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
COPY --from=frontend-builder /app/frontend/dist ./internal/transport/httpapi/webdist/dist
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath \
    -ldflags="-s -w -X github.com/lagrangian-dev/lagrangian/internal/version.Version=${VERSION} -X github.com/lagrangian-dev/lagrangian/internal/version.Commit=${COMMIT} -X github.com/lagrangian-dev/lagrangian/internal/version.BuildTime=${BUILD_TIME}" \
    -o /out/lagrangian-server ./cmd/lagrangian-server

FROM alpine:3.21
RUN apk add --no-cache ca-certificates git tzdata \
    && adduser -D -u 10001 lagrangian \
    && mkdir -p /data && chown -R lagrangian:lagrangian /data
COPY --from=go-builder /out/lagrangian-server /usr/local/bin/lagrangian-server
USER lagrangian
ENV LAGRANGIAN_HOME=/data \
    LAGRANGIAN_SECRET_BACKEND=file
VOLUME ["/data"]
EXPOSE 19000
ENTRYPOINT ["/usr/local/bin/lagrangian-server", "--home", "/data", "--host", "0.0.0.0", "--port", "19000"]
