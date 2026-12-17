# Relay image: libsrt 1.5.7 built with socket groups (bonding) + Go relay + web dashboard.
# Build from the repo root:  docker build -f deploy/aws/Dockerfile -t srt-relay .
FROM golang:1.24-bookworm AS build
ARG SRT_VERSION=v1.5.7
COPY scripts/build-libsrt.sh /tmp/build-libsrt.sh
RUN bash /tmp/build-libsrt.sh "$SRT_VERSION" /usr/local
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY internal ./internal
COPY relay ./relay
RUN CGO_ENABLED=1 go build -trimpath -ldflags "-s -w" -o /out/relay ./relay

FROM debian:bookworm-slim
RUN apt-get update -q && apt-get install -y -q --no-install-recommends libssl3 ca-certificates \
 && rm -rf /var/lib/apt/lists/*
COPY --from=build /usr/local/lib/libsrt.so* /usr/local/lib/
COPY --from=build /usr/local/bin/srt-live-transmit /usr/local/bin/
COPY --from=build /out/relay /usr/local/bin/relay
COPY web /srv/web
RUN ldconfig && useradd -r -u 10001 relay && mkdir -p /data && chown relay /data
USER relay
ENV RELAY_HTTP=127.0.0.1:8080 RELAY_SRT_PORT=9000 RELAY_DATA=/data RELAY_WEB=/srv/web
VOLUME /data
ENTRYPOINT ["/usr/local/bin/relay"]
