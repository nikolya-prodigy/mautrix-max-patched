# Multi-stage Dockerfile for mautrix-max bridge

# --- Stage 1: Build Binary ---
FROM golang:1.25-bookworm AS builder

RUN apt-get update && apt-get install -y --no-install-recommends \
    libolm-dev \
    gcc \
    g++ \
    make \
    ca-certificates \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /build

# Cache module downloads separately from source changes
COPY go.mod go.sum ./
RUN go mod download

# Copy source tree
COPY cmd ./cmd
COPY internal ./internal
COPY pkg ./pkg

RUN CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o /build/mautrix-max-bin ./cmd/mautrix-max \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /build/max-cleanup ./cmd/max-cleanup

# --- Stage 2: Runtime Container ---
FROM debian:bookworm-slim

RUN apt-get update && apt-get install -y --no-install-recommends \
    libolm3 \
    ca-certificates \
    tzdata \
    locales \
    chromium \
    ffmpeg \
    && sed -i -e 's/# ru_RU.UTF-8 UTF-8/ru_RU.UTF-8 UTF-8/' /etc/locale.gen \
    && locale-gen \
    && rm -rf /var/lib/apt/lists/*

RUN groupadd --gid 1000 mautrix \
    && useradd --uid 1000 --gid 1000 --create-home --shell /usr/sbin/nologin mautrix \
    && mkdir -p /app /data \
    && chown -R mautrix:mautrix /app /data

ENV LANG=ru_RU.UTF-8
ENV LANGUAGE=ru_RU:ru
ENV LC_ALL=ru_RU.UTF-8

WORKDIR /app

COPY --from=builder --chown=mautrix:mautrix /build/mautrix-max-bin /app/mautrix-max

COPY --from=builder --chown=mautrix:mautrix /build/max-cleanup /app/max-cleanup

USER mautrix

VOLUME ["/data"]

EXPOSE 29318

HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
    CMD ["bash", "-c", "exec 3<>/dev/tcp/127.0.0.1/29318"]

ENTRYPOINT ["/app/mautrix-max"]
CMD ["-c", "/data/config.yaml"]
