FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine3.24 AS builder

ARG TARGETOS
ARG TARGETARCH
ARG BUILD_TAG=dev
ARG BUILD_COMMIT=unknown
ARG BUILD_DATE=unknown
ARG BUILD_SOURCE=local
ARG DEFAULT_SIGN_PROVIDER=local

ENV GOTOOLCHAIN=local

WORKDIR /src
RUN apk add --no-cache git ca-certificates tzdata curl

COPY go.mod go.sum ./
RUN go mod download

COPY scripts/fetch-douyin-cli.sh scripts/
RUN sh scripts/fetch-douyin-cli.sh "$TARGETOS" "$TARGETARCH" /out

COPY . .
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w -X main.buildTag=${BUILD_TAG} -X main.buildCommit=${BUILD_COMMIT} -X main.buildDate=${BUILD_DATE} -X main.buildSource=${BUILD_SOURCE} -X main.defaultSignProvider=${DEFAULT_SIGN_PROVIDER} -X github.com/jwwsjlm/douyinLive/v2/internal/server.defaultCLIAccountsDir=/var/lib/douyin-open-cli/gateway" -o /out/douyinLive ./cmd/main

FROM debian:bookworm-slim
ARG TARGETARCH

RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates dbus-bin tzdata wget \
    && rm -rf /var/lib/apt/lists/* \
    && mkdir -p /var/lib/douyin-open-cli \
    && ln -sfn /var/lib/douyin-open-cli/machine-id /etc/machine-id
WORKDIR /app

COPY --from=builder /out/ /app/
COPY config.example.yaml /app/config.example.yaml
COPY --chmod=0755 scripts/docker-entrypoint.sh /app/docker-entrypoint.sh
RUN --network=none --mount=type=tmpfs,target=/tmp --mount=type=tmpfs,target=/var/lib/douyin-open-cli \
    /app/docker-entrypoint.sh --version >/dev/null && dbus-uuidgen --get=/etc/machine-id >/dev/null && \
    if [ "$TARGETARCH" = amd64 ]; then \
        mkdir -p /app/.douyin-cli-native /tmp/cache/pc-device-sdk-go && \
        ln -s /app/.douyin-cli-native /tmp/cache/pc-device-sdk-go/native && \
        (HOME=/tmp XDG_CACHE_HOME=/tmp/cache /app/douyin-open-cli auth login --begin >/dev/null 2>&1 || :) && \
        test -s /app/.douyin-cli-native/linux_amd64/*/linux_amd64.so && chmod -R a+rX /app/.douyin-cli-native; \
    fi

EXPOSE 1088

HEALTHCHECK --interval=30s --timeout=3s --start-period=10s --retries=3 \
  CMD wget -q -O - http://127.0.0.1:1088/health >/dev/null || exit 1

ENTRYPOINT ["/app/docker-entrypoint.sh"]
