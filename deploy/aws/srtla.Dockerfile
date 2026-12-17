# Optional SRTLA receiver (BELABOX srtla) that forwards bonded SRTLA traffic to the relay's SRT port.
FROM debian:bookworm-slim AS build
ARG SRTLA_REF=main
RUN apt-get update -q && apt-get install -y -q --no-install-recommends build-essential git ca-certificates cmake \
 && git clone https://github.com/BELABOX/srtla.git /src && cd /src && git checkout "$SRTLA_REF" \
 && (make || (cmake -B build -S . && cmake --build build && cp build/srtla_rec build/srtla_send .))
FROM debian:bookworm-slim
COPY --from=build /src/srtla_rec /usr/local/bin/srtla_rec
RUN useradd -r -u 10002 srtla
USER srtla
ENTRYPOINT ["/usr/local/bin/srtla_rec"]
