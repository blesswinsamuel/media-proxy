FROM --platform=$BUILDPLATFORM golang:1.26-bookworm AS builder

WORKDIR /app

RUN apt-get update && apt-get install -y gcc-aarch64-linux-gnu gcc-x86-64-linux-gnu && apt-get clean
RUN dpkg --add-architecture arm64 && dpkg --add-architecture amd64

ARG TARGETOS
ARG TARGETARCH
RUN apt-get update && apt-get install -y libvips-dev:${TARGETARCH} && apt-get clean

COPY go.mod go.sum ./
RUN go mod download

COPY . .

# https://gist.github.com/ryankurte/69a6ae74a60a0ea0b68e7f3ef43f44b2
RUN if [ "${TARGETARCH}" = "arm64" ] ; then \
    export CC=aarch64-linux-gnu-gcc ; \
    export PKG_CONFIG_LIBDIR=/usr/lib/aarch64-linux-gnu/pkgconfig:/usr/share/pkgconfig ; \
    elif [ "${TARGETARCH}" = "amd64" ] ; then \
    export CC=x86_64-linux-gnu-gcc ; \
    export PKG_CONFIG_LIBDIR=/usr/lib/x86_64-linux-gnu/pkgconfig:/usr/share/pkgconfig ; \
    fi ; \
    CGO_ENABLED=1 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -o media-proxy .

FROM debian:bookworm-slim

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates libvips42 libjemalloc2 && \
    rm -rf /var/lib/apt/lists/* && \
    ln -s /usr/lib/*-linux-gnu/libjemalloc.so.2 /usr/local/lib/libjemalloc.so.2

ENV LD_PRELOAD=/usr/local/lib/libjemalloc.so.2
ENV MALLOC_CONF="background_thread:true,dirty_decay_ms:1000,muzzy_decay_ms:1000"
ENV VIPS_DISC_THRESHOLD="10m"

COPY --from=builder /app/media-proxy /go/bin/media-proxy

ENTRYPOINT ["/go/bin/media-proxy"]
