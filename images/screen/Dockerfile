# syntax=docker/dockerfile:1.7

FROM golang:1.26-bookworm AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags "-X github.com/OrlojHQ/meridian/internal/buildinfo.Version=${VERSION} -X github.com/OrlojHQ/meridian/internal/buildinfo.Commit=${COMMIT} -X github.com/OrlojHQ/meridian/internal/buildinfo.Date=${BUILD_DATE}" \
    -o /out/meridian-screend ./cmd/meridian-screend

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
        ca-certificates \
        chromium \
        ffmpeg \
        fonts-dejavu-core \
        fonts-liberation \
        openbox \
        tigervnc-standalone-server \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd -g 10002 screen \
    && useradd -u 10002 -g 10002 -m -d /home/screen -s /bin/sh screen

COPY --from=builder /out/meridian-screend /usr/local/bin/meridian-screend

USER 10002:10002
ENV HOME=/home/screen \
    DISPLAY=:99 \
    XDG_CONFIG_HOME=/tmp/xdg-config \
    XDG_CACHE_HOME=/tmp/xdg-cache \
    XDG_RUNTIME_DIR=/tmp/xdg-runtime

EXPOSE 7790
ENTRYPOINT ["/usr/local/bin/meridian-screend"]
CMD ["serve"]
