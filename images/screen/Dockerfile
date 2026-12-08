# syntax=docker/dockerfile:1.7@sha256:a57df69d0ea827fb7266491f2813635de6f17269be881f696fbfdf2d83dda33e

FROM golang:1.26.11-bookworm@sha256:dc40a13b61304647ed7e5d581d246b86413dfc29d63c6d018310feb93cd98fc0 AS builder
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

FROM debian:bookworm-slim@sha256:abd67ffcfa541b485a3dff59865ab629aa048a6c613e639d36e7456b0b229241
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

# meridian-screend gives its children a minimal environment of its own, with
# XDG directories under its private temp directory. It opens no port under
# Docker (the tunnel runs over the attached stdio); under Kubernetes it serves
# the tunnel over mutual TLS on 7790. The runtime supplies an init process
# (Docker Init, or the pod's shared process namespace) to reap the browser's
# children.
USER 10002:10002
ENV HOME=/home/screen

ENTRYPOINT ["/usr/local/bin/meridian-screend"]
CMD ["serve", "--tunnel=stdio", "--egress=capsule_only"]
