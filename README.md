# srt-relay

Low-latency SRT contribution system for Everyday Astronaut live production: camera sites on Starlink / 5G push SRT to a relay
on AWS, which fans each camera out to any number of decoders in the production trailer.

```
 Camera site (Starlink / 5G)          AWS (EC2 + Elastic IP)                   Production trailer
 ┌──────────────────────────┐        ┌──────────────────────────────┐        ┌─────────────────────────┐
 │ Z CAM E2 ─RTSP─┐         │ Uplink │ relay  (Go + libsrt 1.5.7)   │Downlink│ srt-edge receiver        │
 │ SDI ─DeckLink──┤ srt-edge├──SRT──▶│  - Stream ID routing         ├──SRT──▶│  ─UDP/SRT─▶ Kiloview D300│
 │ Kiloview E3 ─LAN┘ (Pi 5 /│ 1+1 or │  - 1-to-many fan-out, inline │        │  ─DeckLink SDI out       │
 │ or E3 direct ─────N100)  │ SRTLA  │  - per-stream AES passphrase │        │ Kiloview D300 (direct)   │
 └──────────────────────────┘        │  - 1 s SRT stats, optimizer  │        └─────────────────────────┘
                                     │  - edge control channel      │
                                     │ Caddy HTTPS ─ dashboard/API  │
                                     └──────────────────────────────┘
```

| Path | What |
|---|---|
| `relay/` | relay server: SRT listener (Stream ID `#!::r=<stream>,m=publish|request`, socket groups via `SRTO_GROUPCONNECT`), fan-out, stats, optimizer, REST + WebSocket API, static dashboard |
| `edge/` | `srt-edge` agent for Raspberry Pi 5 / Intel N100: Z CAM / SDI / LAN sender with closed-loop ABR, multi-WAN, receiver to UDP/SRT/DeckLink |
| `internal/srt` | CGo binding to libsrt (options, listen callback, bstats, socket groups) |
| `internal/optimizer` | Starlink Path Optimizer: grades, issues, latency/FEC recommendations, presets |
| `internal/abr`, `internal/zcam` | ABR controller and Z CAM HTTP API client |
| `web/` | dashboard (being built separately; API in [docs/WEB_API.md](docs/WEB_API.md)) |
| `deploy/aws/` | Docker image, compose (relay + Caddy + optional SRTLA receiver), Terraform for EC2 |
| `tests/e2e/` | real end-to-end harness (mock Z CAM, Starlink impairment proxy, multi-WAN) |

## Latency

Built to match live local camera feeds, so the default profile is **Ultra-Low Latency**:

- Relay forwards each packet inline from the publisher's receive loop to every subscriber (no queue, measured transit ~2-7 µs on the
  test host). Only the two SRT legs buffer: TSBPD on, too-late packet drop on.
- Per-leg latency 80-120 ms, sized at 2.5-3x the path RTT plus jitter; low-delay 2D FEC (`fec,cols:8,rows:4,layout:staircase,arq:always`)
  on the Starlink uplink; Broadcast 1+1 over two WANs when available.
- Edge: Z CAM and Kiloview feeds are remuxed with zero re-encode; SDI encodes use no B-frames, zerolatency tuning, 0.5 s closed GOP,
  CBR with a half-second VBV.
- The API exposes a per-leg breakdown per subscriber (uplink latency + RTT/2 + relay transit + downlink latency + RTT/2) for frame sync
  and audio delay. On loopback with the defaults that is ~250 ms of SRT transport.

Presets: Ultra-Low Latency (120 ms), Balanced (500 ms, ARQ only), High-Resilience (1500 ms, FEC 10x10), Starlink Emergency (2500 ms, FEC 5x5).
Raise latency when the optimizer reports unrecovered drops; it gives the exact number.

## Quick start (local)

```bash
sudo ./scripts/build-libsrt.sh            # libsrt 1.5.7 with ENABLE_BONDING=ON (distro libsrt has no socket groups)
go build -o build/relay ./relay && go build -o build/srt-edge ./edge
./build/relay -http 127.0.0.1:8080 -srt-port 9000 -web ./web -password devpass
```

Relay settings (flag / env): `-http` RELAY_HTTP `:8080`, `-srt-port` RELAY_SRT_PORT 9000, `-srt-bind` RELAY_SRT_BIND, `-password`
RELAY_PASSWORD, `-api-token` RELAY_API_TOKEN, `-edge-token` RELAY_EDGE_TOKEN, `-public-host` RELAY_PUBLIC_HOST, `-latency`
RELAY_LATENCY_MS 80, `-peer-idle` RELAY_PEER_IDLE_MS 5000, `-rcvbuf/-sndbuf/-fc`, `-oheadbw` RELAY_OHEADBW 25, `-srtla-port`
RELAY_SRTLA_PORT, `-auto-create` RELAY_AUTO_CREATE=1, `-data` RELAY_DATA, `-web` RELAY_WEB.

## Device setup

Create a stream (dashboard or `POST /api/streams` `{"name":"cam-a","passphrase":"..."}`); `GET /api/streams/cam-a/urls` returns these ready to paste.

**Kiloview E3 (encoder, publish)** - SRT, Mode Caller, Address `<relay host>`, Port `9000`, Stream ID `#!::r=cam-a,m=publish`,
Latency 120, Encryption AES-128 + passphrase. Encoder: H.264, no B-frames / low-latency mode, GOP 0.5-1 s.

**Kiloview D300 (decoder, request)** - SRT, Caller, same address/port, Stream ID `#!::r=cam-a,m=request,u=d300`, Latency 120, passphrase.
If a device cannot send a Stream ID, give the stream `publish_port` / `play_port` (UDP 9001-9100 are opened by Terraform) and use that port without a Stream ID.

**Monitoring** - `ffplay "srt://<host>:9000?streamid=%23!::r=cam-a,m=request&passphrase=..."`.

## Edge agent (Pi 5 / N100)

```bash
git clone <this repo> && cd srt-relay
sudo ./edge/install.sh zcam-sender        # builds libsrt + srt-edge, installs systemd units
sudoedit /etc/srt-edge/config.json        # relay host, edge token, stream, passphrase, camera IP
sudo systemctl start srt-edge && journalctl -fu srt-edge
```

Examples in `edge/examples/`: `zcam-sender`, `zcam-sender-multiwan`, `srtla-sender`, `sdi-sender` (DeckLink + VAAPI),
`lan-kiloview-sender` (E3 -> UDP 5000 on the edge), `receiver-udp`, `receiver-decklink`, `receiver-srt-d300`.

- **zcam**: pulls `rtsp://<camera>/live_stream` and remuxes to MPEG-TS with no re-encode; ABR sets the camera's encoder bitrate live
  through `/ctrl/stream_setting?index=stream1&bitrate=<bps>`.
- **sdi**: DeckLink or V4L2 capture, x264/x265 or VAAPI/NVENC/QSV encode; ABR changes restart the encoder (~0.5 s).
- **lan**: forwards an existing TS (UDP/multicast or SRT listener) from a Kiloview E3 on the camera LAN; no ABR.
- **receiver**: pulls a stream from the relay and outputs UDP (to a D300 or decoder), a local SRT listener, or DeckLink SDI.
- Telemetry (1 s heartbeat) and remote control (latency, FEC, ABR range, presets, multi-WAN mode) via the relay API.

## Multi-WAN

The relay accepts single sockets and libsrt socket groups on the same port. The edge supports:

| Mode | How | Use |
|---|---|---|
| `broadcast` | `SRT_GTYPE_BROADCAST`: every packet on every link, receiver keeps the first copy | 1+1 hitless (Starlink + 5G, or two Starlinks). Default when 2+ links |
| `backup` | `SRT_GTYPE_BACKUP`: one active link, standby links take over on stability timeout | save cellular data |
| `srtla` | BELABOX `srtla_send` spreads packets over links by capacity; `srtla_rec` on AWS reassembles | aggregating several weak links |

`srt-edge -wan-mode broadcast -wan-ifaces eth1:10,wwan0:5` (or `wan.links` in the config). Each member socket is bound to its
interface's IP. Per-link state and stats appear in the heartbeat (`srt.members`) and on the relay (`uplink.members`).

### Linux policy routing (required for multi-WAN)

Binding a socket to a source IP does not choose the outgoing interface; the main routing table still sends everything out of the
default route. Add one routing table per WAN and a rule per source address:

```bash
# Starlink on eth1 (DHCP 192.168.1.50, gateway 192.168.1.1), 5G modem on wwan0 (10.64.12.7, point-to-point)
sudo ip route add 192.168.1.0/24 dev eth1 src 192.168.1.50 table 101
sudo ip route add default via 192.168.1.1 dev eth1 src 192.168.1.50 table 101
sudo ip rule add from 192.168.1.50 table 101 priority 101
sudo ip route add default dev wwan0 src 10.64.12.7 table 102
sudo ip rule add from 10.64.12.7 table 102 priority 102
ip rule; ip route show table 101; ip route show table 102
# verify: each path reaches the relay
ping -I 192.168.1.50 -c3 <relay ip>; ping -I 10.64.12.7 -c3 <relay ip>
```

`edge/multiwan-routing.sh` (installed as `srt-edge-routing`) does this from `/etc/srt-edge/routing.env`
(`WAN_LINKS="eth1:101 wwan0:102"`); enable `srt-edge-routing.service` and the `srt-edge-routing.timer` refresh (re-applies
when DHCP addresses change). Dual Starlink: same recipe with two Ethernet interfaces. Keep each dish/modem in its own subnet. If both
links give the same private subnet, put one behind a router or change its LAN range first.

### SRTLA

Edge: install `srtla_send` (build https://github.com/BELABOX/srtla), use `edge/examples/srtla-sender.json`. The agent writes the
link IP list to `/run/srt-edge/srtla_ips`, runs `srtla_send 6000 <relay> 5000 <ips file>` and sends SRT to `127.0.0.1:6000`.
Relay: `docker compose --profile srtla up -d` starts `srtla_rec 5000 127.0.0.1 9000`; set `RELAY_SRTLA_PORT=5000`.

## AWS

See [deploy/aws/README.md](deploy/aws/README.md): Terraform (EC2 + Elastic IP + security group + cloud-init), Docker Compose with Caddy
HTTPS, cost estimate.

## Tests

```bash
go test ./...                             # unit + integration (real libsrt on loopback, incl. socket groups)
./scripts/fetch-mediamtx.sh && python3 tests/e2e/run_e2e.py   # full end-to-end, ~3.5 min, needs ffmpeg
SRTLA_BIN_DIR=/usr/local/bin python3 tests/e2e/run_srtla.py
python3 tests/e2e/capture_api_examples.py # regenerates docs/examples/*.json from a live run
```

The E2E harness runs real processes: FFmpeg H.264 -> MediaMTX RTSP + mock Z CAM HTTP API -> `srt-edge` (zcam mode) -> UDP impairment
proxy (Gilbert-Elliott burst loss ~5%, 40-120 ms jitter spikes, "Starlink") -> relay -> two `srt-edge` receivers + one stock
FFmpeg/libsrt subscriber; then a Broadcast 1+1 group sender over two independently impaired links. It checks MPEG-TS continuity
counters and decodes every capture.

Last run (Dec 17 2026): **31/31 E2E checks passed**, **37 Go tests passed** (1 skipped: broadcast group + FEC, see below), and the
SRTLA harness (tests/e2e/run_srtla.py) **5/5**. Highlights:

- Real SRT_TRACEBSTATS through the impaired Starlink path: loss avg 4.67% (peak 12.9%), 531 retransmits, 441 FEC recoveries,
  54 unrecovered drops at 120 ms, RTT 41-119 ms. Optimizer: grade F, recommends 360 ms + FEC 8x4 and the Starlink Emergency preset;
  downlinks stay "good".
- Z CAM ABR: 6000 -> 3000 -> 2250 -> 1687 -> 1500 kbps under loss, then back up in 10% steps to 3886 kbps after the path cleared.
- Receivers: 0 lost TS packets in the clean and recovered phases; ~2.5% of frames hit during 5% burst loss at 120 ms (expected; that is
  what the latency recommendation fixes). Stock FFmpeg subscriber: 4973 frames, 0 lost TS packets.
- Per-leg latency breakdown: 120 + 21.6/2 + 0.004 + 120 + 0/2 = 250.8 ms per subscriber.
- Broadcast 1+1 with link A at heavy loss and then link B killed: 777 frames, 0 lost TS packets, 0 decode errors.
- SRTLA (srtla_send -> srtla_rec -> relay) over two source IPs: 438 frames, 0 lost TS packets.

## libsrt notes (1.5.7)

- Distro packages are built without bonding; use `scripts/build-libsrt.sh`.
- Groups reject `SRTO_TRANSTYPE` and `SRTO_TSBPDMODE` as group options (they are the defaults anyway).
- `srt_bstats` on a group handle returns zeros: stats are read per member.
- Packet filter (FEC) on a **broadcast** group corrupts the stream in testing; FEC is disabled for broadcast (duplication covers loss).
  FEC on **backup** groups works.
- On the receiving side every backup member reports `running`; the active link is derived from per-member traffic.
