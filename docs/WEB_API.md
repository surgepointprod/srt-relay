# SRT Relay Web API

Reference for building the dashboard in `web/`. Everything here matches the Go code in `relay/` and
`internal/`; every example in `docs/examples/` is a real response captured from a running relay
(`tests/e2e/capture_api_examples.py`: mock Z CAM over a simulated degraded Starlink path, an edge receiver,
and a 2-link broadcast 1+1 multi-WAN sender). Regenerate them any time with that script.

- Base URL: the relay HTTP listener (default `:8080`; behind Caddy in production at `https://<host>/`).
- All bodies are JSON (`Content-Type: application/json`). All responses carry `Cache-Control: no-store`.
- Errors are always `{"error": "<message>"}` with a 4xx status.
- Times: `t`, `connected_at`, `last_seen`, `last_set_at`, `server_time` are Unix **milliseconds**.
  `created_at` is RFC 3339. Durations are suffixed (`_ms`, `_s`, `_us`).
- Rates: `*_mbps` = megabits/s, `*_kbps` = kilobits/s, `*_pct` = percent (0-100).
- The web UI must never invent numbers: if a field is absent/`null` (no publisher, no sample yet, edge offline), show an empty state.

## 1. Static files

`GET /<anything not under /api/>` serves files from the `-web` directory (`RELAY_WEB`). Unknown paths fall back to
`/index.html` (SPA routing). `/` is sent with `Cache-Control: no-cache`. Fonts live in `web/fonts/`
(`ibm-plex-sans-400/500/600.woff2`, `ibm-plex-mono-400.woff2`). Static files are **not** behind auth; the API is.

Security headers on every response: `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer`, `X-Frame-Options: DENY`.

## 2. Authentication

Auth is enabled when the relay has a password (`-password` / `RELAY_PASSWORD`). With no password every endpoint is open
(local development only).

| Caller | Mechanism |
|---|---|
| Browser dashboard | `POST /api/login` sets the `srtrelay_session` cookie |
| Scripts / CI | `Authorization: Bearer <RELAY_API_TOKEN>` (only when an API token is configured) |
| Edge agents | `Authorization: Bearer <RELAY_EDGE_TOKEN>` on `/api/edge/heartbeat` only (falls back to the password when no edge token is set) |

Session cookie: `srtrelay_session`, 64 hex chars, `Path=/`, `HttpOnly`, `SameSite=Strict`, `Max-Age=604800` (7 days),
`Secure` when the request is TLS or `X-Forwarded-Proto: https` (Caddy sets this). Sessions are held in memory: a relay
restart logs everyone out. Use `fetch(..., {credentials: "same-origin"})`; the cookie is sent automatically and is not
readable from JS.

Flow:

1. `GET /api/session` -> `{"authenticated": false, "auth_enabled": true}` -> show the login form.
2. `POST /api/login` `{"password": "..."}` -> 200 `{"ok": true}` + cookie; wrong password -> 401 `{"error": "wrong password"}`
   (each wrong attempt is delayed 400 ms, serialized). Malformed body -> 400.
3. Any guarded endpoint without a valid session -> 401 `{"error": "unauthorized"}`: return to the login form.
4. `POST /api/logout` -> `{"ok": true}`, cookie cleared (always 200).

## 3. Endpoint summary

| Method | Path | Auth | Purpose |
|---|---|---|---|
| GET | `/api/health` | none | liveness, libsrt version |
| POST | `/api/login` | none | start session |
| POST | `/api/logout` | none | end session |
| GET | `/api/session` | none | is this browser logged in |
| GET | `/api/info` | session/token | relay settings, optimizer presets, thresholds |
| GET | `/api/streams` | session/token | all streams, full views, **no** history |
| POST | `/api/streams` | session/token | create stream |
| GET | `/api/streams/{name}` | session/token | one stream incl. history (`?history=N`) |
| DELETE | `/api/streams/{name}` | session/token | delete stream (disconnects everyone) |
| POST | `/api/streams/{name}/profile` | session/token | set optimizer profile for the stream |
| GET | `/api/streams/{name}/urls` | session/token | ready-to-paste SRT caller URLs (Kiloview E3, D300, Edge Agent, ffmpeg/VLC) |
| GET | `/api/edges` | session/token | edge agents: telemetry, Z CAM, ABR, WAN links, desired config |
| POST | `/api/edges/{id}/config` | session/token | push latency / FEC / ABR / preset / multi-WAN to an edge |
| POST | `/api/edge/heartbeat` | edge token | edge telemetry in, desired config out (used by `srt-edge`) |
| GET | `/api/ws` | session/token | WebSocket, 1 s ticks with all streams + edges |

## 4. Endpoints

### GET /api/health
`{"ok": true, "srt_version": "1.5.7"}` (`examples/health.json`).

### GET /api/session
`{"authenticated": bool, "auth_enabled": bool}`.

### GET /api/info  (`examples/info.json`)

| Field | Type | Meaning |
|---|---|---|
| `srt_version` | string | libsrt version the relay is linked against |
| `socket_groups` | bool | libsrt built with bonding (multi-WAN groups accepted) |
| `srt_port` | int | the shared SRT listener UDP port (stream-id routing) |
| `srtla_port` | int | public SRTLA port (0 = SRTLA sidecar not advertised) |
| `public_host` | string | host used in device URLs (`RELAY_PUBLIC_HOST`, else the request Host) |
| `auth_enabled` | bool | |
| `relay_latency_ms` | int | listener latency floor; callers may request more (SRT uses max of both sides) |
| `fixed_port_min` | int | lowest allowed `publish_port`/`play_port` when creating a stream: 1024 |
| `fixed_port_max` | int | highest allowed `publish_port`/`play_port`: 65535. The shared `srt_port` itself is refused, and a port already used by another stream is refused (400). Which ports are actually reachable from the internet depends on the AWS security group (Terraform opens UDP 9001-9100 by default) |
| `presets` | Preset[] | optimizer profiles, see section 6 |
| `default_profile` | string | `"ultra_low_latency"` |
| `thresholds` | object | `burst_loss_pct` 3, `rtt_spike_ms` 60, `high_rtt_ms` 150, `high_jitter_ms` 20, `sustained_loss_pct` 1 |

### POST /api/streams  (`examples/create-stream.json`)

Request (StreamDef; only `name` required):

| Field | Type | Rules |
|---|---|---|
| `name` | string | letters, digits, `. _ -`, max 63 chars |
| `passphrase` | string | optional, 10-79 chars; enables AES on both legs (callers must use the same passphrase) |
| `latency_ms` | int | optional per-stream override, 0 = use profile |
| `profile` | string | optional, one of the preset ids or `custom`; default `ultra_low_latency` |
| `publish_port` / `play_port` | int | optional dedicated UDP listener ports for devices that cannot send a Stream ID; `fixed_port_min`..`fixed_port_max` from `/api/info` (1024-65535), not the shared `srt_port`, not already used by another stream; open the port in the AWS security group (Terraform opens UDP 9001-9100) |

Responses: 201 + StreamView (section 5); 409 `{"error":"stream already exists"}`; 400 with one of
`invalid stream name (letters, digits, . _ -; max 63)`, `SRT passphrase must be 10-79 characters`, `latency out of range`,
`unknown profile "x"`, `port N not allowed`. Stream definitions persist in `<data>/state.json`.

### GET /api/streams
Array of StreamView, history omitted (`history` absent on each connection). Use it for the overview.

### GET /api/streams/{name}?history=N
StreamView with up to N 1 s samples per connection (default and max 300 = 5 min). 404 `{"error":"no such stream"}`.
Use it once to backfill charts, then append WebSocket samples.

### DELETE /api/streams/{name}
`{"ok": true}`; closes publisher and subscribers. 404 if unknown.

### POST /api/streams/{name}/profile
`{"profile": "balanced"}` -> `{"ok": true}`. Changes which optimizer profile the analysis/recommendation uses for this stream
(it does not reconfigure callers; use the edge config endpoint for that). 400 on unknown profile or stream.

### GET /api/streams/{name}/urls  (`examples/stream-urls.json`)
Array of DeviceURL: `{device, role, url, fields, snippet?}`.

| device | role | notes |
|---|---|---|
| `Kiloview E3` | publish | `fields` map is the E3 SRT form: Mode, Address, Port, Stream ID, Latency (ms), Passphrase, Key length |
| `Kiloview D300` | request | Stream ID `#!::r=<name>,m=request,u=d300` |
| `Edge Agent` | publish | `snippet` = JSON block for `/etc/srt-edge/config.json` |
| `ffmpeg / VLC` | request | monitor URL, `u=monitor` |

`url` is `srt://<public_host>:<port>?latency=<profile latency>&mode=caller&passphrase=...&streamid=<url-encoded>`. When the
stream has `publish_port`/`play_port`, the URL uses that port and omits the Stream ID. Passphrases appear here in clear text
(authenticated users only) because operators must paste them into devices; mask them in the UI with a reveal/copy control.

### GET /api/edges  (`examples/edges.json`)
Array of EdgeView = the edge's last heartbeat (section 7) plus:

| Field | Type | Meaning |
|---|---|---|
| `last_seen` | ms | last heartbeat |
| `age_s` | float | seconds since last heartbeat |
| `online` | bool | heartbeat within 5 s |
| `remote` | string | edge address as seen by the relay (`X-Forwarded-For` when proxied) |
| `desired` | EdgeConfig | config the relay wants the edge to run |
| `pending` | bool | `desired.version > config.version`: the edge has not applied the change yet |

Edges are known after their first heartbeat; desired configs persist across relay restarts.

### POST /api/edges/{id}/config  (`examples/edge-config-*.json`)
Partial update; every field optional (ConfigPatch):

| Field | Type | Validation |
|---|---|---|
| `preset` | string | preset id; applies latency, FEC, oheadbw, ABR range; with 2+ WAN links also sets `multi_wan: "broadcast"` and FEC off |
| `latency_ms` | int | 20-20000 |
| `fec` | string | libsrt packet filter, e.g. `fec,cols:8,rows:4,layout:staircase,arq:always`; `""` disables |
| `oheadbw_pct` | int | 5-100 (SRTO_OHEADBW, retransmission headroom) |
| `abr` | `{enabled, min_kbps, max_kbps}` | 100 <= min <= max <= 200000. For Z CAM senders this drives the camera encoder bitrate over its HTTP API |
| `multi_wan` | string | `single` / `broadcast` / `backup` / `srtla`; non-single needs the edge to report 2+ WAN links |

Explicit field values in the same request override the preset; any manual change sets `preset` to `custom`.
Response: the new desired EdgeConfig with `version` incremented. The edge picks it up on its next heartbeat (default every 1 s),
reconnects SRT with the new options where needed, and echoes the version in `config.version`; `pending` turns false.
Errors (400): `unknown edge "id"`, `unknown preset "x"`, `latency must be 20-20000 ms`, `overhead bandwidth must be 5-100%`,
`ABR needs 100 <= min <= max <= 200000 kbps` (only when `abr.enabled` is true; a disabled ABR accepts `min_kbps`/`max_kbps` of 0, and rejects negative values or max above 200000 with `ABR min/max must be 0-200000 kbps`), `multi-WAN mode must be single, broadcast, backup or srtla`,
`edge reports N WAN link(s); multi-WAN needs 2+`, FEC validation errors, and
`FEC is not supported on broadcast groups (libsrt 1.5.7); broadcast duplication already recovers loss`.

### POST /api/edge/heartbeat
Body: Heartbeat (section 7). Response: `{"config": EdgeConfig, "server_time": ms}`. 401 with a bad edge token, 400 on an invalid
edge id (same rules as stream names). Not for browsers.

## 5. StreamView  (`examples/stream-detail.json`, `examples/stream-detail-broadcast-group.json`)

| Field | Type | Meaning |
|---|---|---|
| `name` | string | |
| `encrypted` | bool | stream has a passphrase |
| `latency_ms` | int | per-stream override (0 = profile) |
| `profile` | string | optimizer profile id |
| `publish_port`, `play_port` | int? | dedicated ports, omitted when unused |
| `created_at` | RFC 3339 | |
| `publish_count` | int | publisher connections since relay start |
| `reconnects` | int | `publish_count - 1` |
| `forwarded_pkts` | int | packets fanned out from the publisher |
| `relay_transit_us` | float | EWMA of relay receive-to-send time in microseconds (inline forwarding, no queue) |
| `uplink` | ConnView or null | the publisher (camera site -> AWS). null = nothing publishing |
| `downlinks` | ConnView[] | subscribers (AWS -> trailer decoders/D300). `[]` when none |
| `latency_paths` | LatencyPath[] | one per subscriber while a publisher is connected |
| `health` | string | worst of all legs: `idle` / `good` / `warn` / `crit` |
| `edges` | string[] | ids of edge agents that report this stream and sent a heartbeat in the last 5 s, sorted; `[]` when none |

### ConnView (one SRT leg)

| Field | Type | Meaning |
|---|---|---|
| `id` | int | relay connection id |
| `role` | string | `publisher` / `subscriber` |
| `leg` | string | `uplink` / `downlink` |
| `peer` | string | remote ip:port |
| `user` | string | `u=` from the Stream ID (edge id, `d300`, ...) |
| `group` | string | `""` single socket, `broadcast` or `backup` (libsrt socket group) |
| `members` | MemberView[] | group members, `[]` for single sockets |
| `connected_at` | ms | |
| `uptime_s` | int | |
| `latency_ms` | int | negotiated TSBPD latency (SRTO_RCVLATENCY / PEERLATENCY) |
| `fec` | string | negotiated packet filter in canonical order `fec,cols:N,rows:N,layout:L,arq:A`, `""` = ARQ only (see FEC string order below) |
| `encrypted` | bool | |
| `peer_version` | string | caller's libsrt version |
| `sample` | Sample or null | latest 1 s sample (null until the first second has elapsed) |
| `totals` | Totals | life-time counters |
| `queue_drops` | int | subscriber sends refused because its send buffer was full (non-blocking; slow subscribers never stall others) |
| `analysis` | Analysis | optimizer result for this leg (section 6) |
| `history` | Sample[] | only in `GET /api/streams/{name}` and WebSocket (3 newest) |

### Sample (one second of SRT_TRACEBSTATS, `srt_bstats(clear=1)` every 1000 ms)

Senders (subscriber legs at the relay, the edge uplink) and receivers (the relay's publisher leg, edge receivers) map different
libsrt fields; `sending` says which.

| Field | Receiving leg (source field) | Sending leg (source field) |
|---|---|---|
| `t` | sample time ms | |
| `sending` | false | true |
| `rtt_ms` | msRTT | msRTT |
| `rtt_var_ms` | std-dev of rtt_ms over the last 10 samples (computed) | same |
| `bitrate_mbps` | mbpsRecvRate | mbpsSendRate |
| `est_bw_mbps` | mbpsBandwidth (libsrt link capacity estimate) | same |
| `loss_pct` | pktRcvLoss / (pktRecvUnique + pktRcvLoss) x 100 | pktSndLoss / pktSentUnique x 100 |
| `lost_pkts` | pktRcvLoss | pktSndLoss |
| `retrans_pkts` | pktRcvRetrans | pktRetrans |
| `naks` | pktSentNAK | pktRecvNAK |
| `drop_pkts` | pktRcvDrop (too late, lost for good) | pktSndDrop |
| `fec_recovered` | pktRcvFilterSupply | 0 |
| `fec_uncovered` | pktRcvFilterLoss | 0 |
| `fec_extra` | pktRcvFilterExtra (FEC packets received) | pktSndFilterExtra (FEC packets sent) |
| `buffer_ms` | msRcvBuf | msSndBuf |
| `buffer_bytes` | byteRcvBuf | byteSndBuf |
| `buffer_pkts` | pktRcvBuf | pktSndBuf |
| `flight_pkts` | pktFlightSize | pktFlightSize |
| `latency_ms` | msRcvTsbPdDelay | msSndTsbPdDelay |
| `packets` | pktRecvUnique | pktSentUnique |
| `undecrypt` | pktRcvUndecryptTotal (cumulative; non-zero = key mismatch) | 0 |

### Totals (life-time)
`packets, bytes, lost, retrans, naks, dropped, fec_recovered, fec_uncovered, undecrypt` from the libsrt `*Total` counters.
Exception: libsrt has no cumulative received-retransmission counter, so on receiving legs `retrans` is the sum of the 1 s
`retrans_pkts` samples since connect. For groups, `packets/bytes` are the max over members and the loss/retrans/drop/FEC
counters are summed over members.

### MemberView (multi-WAN group member, relay side)

| Field | Type | Meaning |
|---|---|---|
| `id` | int | member socket id |
| `peer` | string | edge link source ip:port (one per WAN) |
| `local` | string | relay address |
| `sock_state` | string | libsrt socket state (`connected`, `broken`, ...) |
| `member_state` | string | `pending` / `idle` (backup standby) / `running` / `broken` |
| `weight` | int | backup priority |
| `result` | int | last operation result for the member |
| `active` | bool | member delivered packets in the last second (receiver-side: libsrt reports every backup member as running, so use `active` to show which link carries traffic) |
| `sample` | Sample? | per-member 1 s stats |

The connection-level `sample` for a group is aggregated from members: broadcast = best member (lowest loss), backup = the active
member. (`srt_bstats` on a group handle returns zeros in libsrt 1.5.7.)

### LatencyPath (glass-to-glass SRT transport estimate per subscriber)

| Field | Meaning |
|---|---|
| `subscriber_id`, `subscriber` | downlink connection id and `u=` name |
| `uplink_latency_ms` | negotiated TSBPD latency of the publisher leg |
| `uplink_rtt_ms` | publisher leg RTT (one-way estimated as RTT/2) |
| `relay_transit_ms` | measured relay forwarding time |
| `downlink_latency_ms` | negotiated TSBPD latency of this subscriber |
| `downlink_rtt_ms` | subscriber RTT |
| `total_ms` | `uplink_latency + uplink_rtt/2 + relay_transit + downlink_latency + downlink_rtt/2` |

It excludes encoder/decoder and capture/display delay. RTT/2 is an estimate (SRT does not measure one-way delay); label it so.
Operators use `total_ms` to set frame sync / audio delay on local camera feeds.

## 6. Starlink Path Optimizer

Each leg gets an Analysis over its last 30 samples, recomputed every second:

`analysis = {leg, grade, score, health, metrics, issues[], recommendation, current_fec}`

- `score` 0-100 starts at 100 minus issue penalties; `grade` A >= 90, B >= 75, C >= 60, D >= 40, else F; `""` with `health: "idle"`
  when there are no samples.
- `health`: `crit` if any issue is crit, else `warn` if any issue, else `good`.
- `metrics`: `rtt_avg_ms, rtt_min_ms, rtt_p95_ms, jitter_ms, loss_avg_pct, loss_peak_pct, burst_seconds` (seconds with loss >= 3%),
  `rtt_spikes` (> 60 ms over min), `retrans, drops, fec_recovered, bitrate_avg_mbps, bandwidth_avg_mbps, headroom_pct,
  buffer_min_ms, buffer_max_ms, latency_ms, pkt_rate, samples`.

Issues (`{code, severity, title, detail}`; render `title` + `detail`, key on `code`):

| code | severity | condition |
|---|---|---|
| `no_data` | crit | bitrate 0 for 3 s |
| `unrecovered_loss` | crit | any `drops` in the window |
| `handoff_bursts` | warn | >= 2 burst seconds, or >= 2 RTT spikes with >= 1% peak loss (Starlink satellite handoffs) |
| `sustained_loss` | warn / crit >= 5% | average loss >= 1% |
| `high_jitter` | warn | jitter >= 20 ms or p95-min RTT >= 90 ms |
| `high_rtt` | warn | average RTT >= 150 ms |
| `bandwidth_saturation` | warn | bitrate > 75% of estimated bandwidth |
| `buffer_pressure` | warn / crit | send buffer > half the latency (crit > 80%) |
| `buffer_underrun` | warn | receive buffer < quarter of the latency |
| `latency_below_rtt` | warn | latency < 2x p95 RTT |

Recommendation: `{profile, latency_ms, fec, fec_cols, fec_rows, fec_overhead_pct, fec_recovery_ms, oheadbw_pct, max_bitrate_kbps,
multi_wan, preset, reasons[]}`. `preset` is the preset id to offer as one-click apply (POST `{"preset": id}` to the stream's sender edge).
In Ultra-Low Latency the recommended latency is 2.5x p95 RTT (3x with loss > 0.5% or bursts) + 1x jitter, floor 80 ms, rounded to
10 ms; FEC is a small staircase matrix with `arq:always`; `multi_wan` is `broadcast` when the edge reports 2+ WAN links
(FEC then off). `reasons` are short strings that explain the numbers.

Presets (`GET /api/info` `presets`):

| id | name | latency | FEC | overhead | oheadbw | ABR kbps | multi-WAN |
|---|---|---|---|---|---|---|---|
| `ultra_low_latency` (default) | Ultra-Low Latency | 120 ms | `fec,cols:8,rows:4,layout:staircase,arq:always` | 37.5% | 25 | 3000-10000 | broadcast |
| `balanced` | Balanced | 500 ms | none (ARQ only) | 0 | 25 | 4000-12000 | broadcast |
| `high_resilience` | High-Resilience | 1500 ms | `fec,cols:10,rows:10,layout:staircase,arq:onreq` | 20% | 50 | 2500-8000 | broadcast |
| `starlink_emergency` | Starlink Emergency | 2500 ms | `fec,cols:5,rows:5,layout:staircase,arq:onreq` | 40% | 100 | 1200-4000 | broadcast |

`custom` is reported when values were edited by hand. Multi-WAN broadcast applies only when the edge has 2+ links.

## 7. Edge telemetry (Heartbeat, also the body of EdgeView)

| Field | Type | Meaning |
|---|---|---|
| `id, name, role` | string | `role` = `sender` / `receiver` |
| `stream` | string | |
| `input_mode` | string? | `zcam` / `sdi` / `lan` (senders) |
| `output_mode` | string? | `udp` / `srt` / `decklink` (receivers) |
| `version, hostname` | string | |
| `uptime_s, cpu_pct, mem_pct` | float | |
| `temp_c` | float? | SoC temperature when readable |
| `srt` | SRTStatus | see below |
| `zcam` | ZCamStatus? | Z CAM senders |
| `encoder` | EncoderStatus? | `{running, mode, codec, bitrate_kbps?, restarts, last_error?, input_mbps}`; `codec: "copy"` = zero re-encode remux |
| `abr` | ABRStatus? | see below |
| `tailscale` | `{installed, backend_state?, ips?, dns_name?}` | |
| `config` | EdgeConfig | config the edge is running now |

FEC string order: libsrt returns `SRTO_PACKETFILTER` in its own parameter order (e.g. `fec,arq:always,cols:8,layout:staircase,rows:4`).
The relay and the edge normalize every `fec` they read back from libsrt (`uplink.fec`, `downlinks[].fec`, edge `srt.fec`) to the canonical
order `fec,cols:N,rows:N,layout:L,arq:A`, the same order used by `config.fec`, presets and `POST /api/edges/{id}/config`, so the strings can be
compared directly. While `multi_wan` is `broadcast`, the edge reports `config.fec: ""` (broadcast groups run without FEC), matching `srt.fec`.
The captured examples in `docs/examples/` show the normalized order.

SRTStatus: `group` (`broadcast`/`backup`/`srtla`/absent = single), `members` (LinkStatus[]), `wan_links`, `connected`,
`state`, `relay` (target), `latency_ms`, `fec`, `encrypted`, `reconnects`, `last_error?`, `sample?` (Sample from the
edge's side of the leg), `totals`, `connected_at?`.

LinkStatus (edge side, per WAN): `{id, iface, local, peer?, state, weight, sample?}`; `state` = `running` / `idle` (backup standby) /
`pending` / `broken` / `down` (configured link that is not a group member right now, e.g. the 5G modem is unplugged). In `srtla` mode every link reports `state: "srtla"` with no per-link sample: srtla_send manages the links and exposes no per-link stats.

ZCamStatus: `{host, reachable, model?, firmware?, serial?, bitrate_kbps, resolution?, codec?, last_set_kbps, last_set_at?, set_count, last_error?}`.
`bitrate_kbps` is what the camera reports; `last_set_kbps` what ABR last commanded.

ABRStatus: `{enabled, current_kbps, min_kbps, max_kbps, state, last_reason, baseline_rtt_ms, steps_down, steps_up}`;
`state` = `disabled` / `holding` / `stepping_down` / `at_min` / `recovering` (stepping up) / `at_max`.
Rules: step down 25% (50% on drops, loss >= 8% or send buffer > 80% of latency) at most every 2 s when loss >= 2%, RTT > baseline + 80 ms,
send buffer > half the latency or send rate > 90% of estimated bandwidth; step up 10% after 10 s stable, then every 4 s (edge-configurable).

EdgeConfig: `{version, latency_ms, fec, oheadbw_pct, abr: {enabled, min_kbps, max_kbps}, preset?, profile, multi_wan}`.

## 8. WebSocket: GET /api/ws

Same-origin only (gorilla/websocket default origin check: `Origin` host must equal `Host`). Auth = session cookie or bearer
token; 401 without. Use `wss://<host>/api/ws` behind Caddy, `ws://127.0.0.1:8080/api/ws` locally.

Server -> client, immediately on connect and then every 1000 ms (`examples/ws-tick.json`):

```json
{"type": "tick", "t": 1797489329000, "streams": [StreamView, ...], "edges": [EdgeView, ...]}
```

Each StreamView carries the 3 newest samples in every `history`; de-duplicate by `t` when appending to charts. Client -> server
messages are read and ignored (the connection closes when the client goes away). Reconnect with backoff on close; on reconnect
backfill with `GET /api/streams/{name}?history=300`.

## 9. Stream IDs and device URLs

Callers use the access-control syntax `#!::r=<stream>,m=publish|request[,u=<user>]`. Missing `m` = `request`. Rejections
(seen by the caller as SRT reject reasons): 1400 bad mode (not publish/request), 1404 unknown stream (unless the relay runs with
`-auto-create`), 1401 when the stream passphrase cannot be applied. A caller with the wrong or missing passphrase is refused by
libsrt's own handshake (SRT_REJ_BADSECRET); a caller that connects without encryption to an encrypted stream fails the same way.
A new publisher on a stream that already has one replaces the old publisher (camera reconnects win; `reconnects` increments).
A Stream ID without the `#!::` prefix is used as the stream name with mode `request`.

## 10. Running locally

```bash
sudo ./scripts/build-libsrt.sh                    # libsrt 1.5.7 with bonding, once
go build -o build/relay ./relay && go build -o build/srt-edge ./edge
./build/relay -http 127.0.0.1:8080 -srt-port 9000 -web ./web -data ./data -password devpass
```

Then open `http://127.0.0.1:8080/`. Feeds:

- Real-looking live data with no hardware: `python3 tests/e2e/capture_api_examples.py` runs relay (port 18080, password
  `e2e-password-1`), mock Z CAM, degraded Starlink proxy, broadcast group sender and a receiver for ~40 s; or run
  `tests/e2e/run_e2e.py` (~3.5 min) for the full scenario. Leave either running while developing by copying the spawn section.
- Any test source: `ffmpeg -re -f lavfi -i testsrc2=size=1280x720:rate=30 -c:v libx264 -tune zerolatency -bf 0 -f mpegts "srt://127.0.0.1:9000?streamid=%23!::r=cam-a,m=publish&latency=120000"`
  (ffmpeg's `latency` is in microseconds), after creating `cam-a` (or start the relay with `-auto-create`).
- Watch: `ffplay "srt://127.0.0.1:9000?streamid=%23!::r=cam-a,m=request"` or `srt-live-transmit "srt://127.0.0.1:9000?streamid=#!::r=cam-a,m=request" udp://127.0.0.1:5000`.
- Edge agents: `./build/srt-edge -config edge/examples/<file>.json` (see `edge/examples/`) (heartbeats need `relay.api` + `relay.token`).
- Live relay: point the UI at the production host; it is served same-origin by the relay so no CORS is involved.

curl:

```bash
curl -c jar -H 'Content-Type: application/json' -d '{"password":"devpass"}' http://127.0.0.1:8080/api/login
curl -b jar http://127.0.0.1:8080/api/streams
curl -b jar -X POST -d '{"name":"cam-b","passphrase":"correct-horse-42"}' http://127.0.0.1:8080/api/streams
curl -b jar -X POST -d '{"preset":"ultra_low_latency"}' http://127.0.0.1:8080/api/edges/cam-a-edge/config
```
