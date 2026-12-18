# srt-edge local setup & status API

`srt-edge` serves a small local web UI and JSON API so an edge box (for example the
trailer receiver in Proxmox CT 210, `10.19.69.182`) can be pointed at the SRT relay
from a browser, without editing `/etc/srt-edge/config.json` over SSH.

- Default URL: `http://<edge-ip>:8080/`
- No authentication: it is meant for the trusted LAN. Anyone who can reach the port can
  read the status and change the config. Saved secrets are never sent back to the browser.
- Implementation: `edge/supervisor.go` (config loading + worker lifecycle),
  `edge/webapi.go` (HTTP API), `edge/web/index.html` (placeholder page until the
  `edge-web-ui` UI lands).

## Command-line flags

| Flag | Env | Default | Meaning |
|---|---|---|---|
| `-config` | | `/etc/srt-edge/config.json` | Config file. Created by `PUT /api/config` if missing (parent directory too). |
| `-http` | `SRT_EDGE_HTTP` | `:8080` | Listen address of the local UI/API. Empty or `off` disables it. |
| `-web` | `SRT_EDGE_WEB` | auto | Directory with the UI files. Auto: `/opt/srt-relay/edge/web`, then `./edge/web`, then the directory next to the binary. If none has an `index.html`, the built-in placeholder page (embedded in the binary) is served. |
| `-wan-ifaces`, `-wan-mode` | | | Unchanged; still override `wan.links` / `wan.mode` when the worker starts. |

## Startup behaviour

- If the config file **does not exist**, or still contains **template placeholders**
  (`<...>` such as `<RELAY_EDGE_TOKEN>`, `<stream passphrase ...>`,
  `<relay IP or hostname, e.g. 3.20.52.16>`, or `relay.example.com` / `example.com`),
  `srt-edge` does **not** exit. It starts the HTTP server and reports
  `"state": "unconfigured"`. No SRT connection is attempted.
- If the file exists but is unreadable or invalid JSON, or fails validation for another
  reason, the state is `"error"` with the reason in `last_error`, and the UI stays up so
  the config can be fixed with `PUT /api/config`.
- With the HTTP server disabled (`-http off`) the old behaviour is kept: a missing or
  invalid config makes `srt-edge` exit with an error.
- The SRT worker (sender or receiver plus relay heartbeat) runs under a supervisor. `PUT /api/config`
  and `POST /api/reconnect` cancel the old worker, wait for it to finish (SRT sockets and the
  local UDP/SRT output are closed), and start a new one with the current config. No systemd
  restart is needed. Stopping can take up to the SRT connect timeout (3 s) if a connection
  attempt is in progress.

## Endpoints

All responses are JSON (`Content-Type: application/json`, `Cache-Control: no-store`) except static files.
Errors are `{"error": "<message>"}`.

| Method | Path | Purpose |
|---|---|---|
| GET | `/api/health` | Liveness + libsrt version |
| GET | `/api/status` | Current state, connection info, live SRT stats, heartbeat state |
| GET | `/api/config` | Saved config with secrets blanked |
| PUT | `/api/config` | Validate, save (atomic, `0600`), restart the worker. `POST` is accepted as an alias. |
| POST | `/api/test` | Test relay reachability, edge token and relay address (does not save) |
| POST | `/api/reconnect` | Restart the SRT worker with the saved config |
| GET | `/`, any other path | Static UI from `-web`; unknown paths without a file extension return `index.html` (SPA fallback); missing files with an extension return 404 |

### GET /api/health

`200`:
```json
{"ok": true, "srt_version": "1.5.7", "version": "0.1.0"}
```

### GET /api/status

`200`, always (also when unconfigured).

| Field | Type | Meaning |
|---|---|---|
| `state` | string | `unconfigured` (no config / placeholders), `connecting` (worker running, not connected yet, no error yet), `connected`, `error` (last SRT connect failed, worker failed, or broken config) |
| `last_error` | string | Empty when healthy. When `connected` but heartbeats fail it holds `relay heartbeat: ...`. |
| `uptime_s` | int | Seconds since `srt-edge` started |
| `config_path` | string | Path of the config file |
| `id`, `name`, `role`, `stream` | string | From the config (defaults applied; hostname when unset) |
| `relay_host`, `relay_port`, `relay_api` | string / int / string | Relay SRT host, SRT port (default 9000), relay HTTP API base URL |
| `output_mode` | string | Receivers only: `udp`, `srt` or `decklink` |
| `output_url` | string | Receivers only: where to pick up the local output. `srt` listener on `0.0.0.0` -> `srt://<local-ip>:<port>`; `udp` -> `udp://<output.udp>`; `decklink` -> `decklink: <device>`. Empty for senders. |
| `srt` | object | Live SRT stats (below) |
| `relay_heartbeat_ok` | bool | Last heartbeat to `relay.api` succeeded |
| `last_heartbeat_at` | string | RFC 3339 UTC time of the last successful heartbeat, `""` if none |
| `worker_running` | bool | A worker is running |
| `worker_starts` | int | Number of worker starts since boot (increments on save/reconnect) |
| `version`, `srt_version` | string | Edge agent and libsrt versions |

`srt` object:

| Field | Type | Meaning |
|---|---|---|
| `connected` | bool | |
| `state` | string | libsrt socket state, or `disconnected` |
| `rtt_ms` | float | Round-trip time |
| `bitrate_kbps` | float | Current receive/send bitrate |
| `loss_pct` | float | Packet loss percentage |
| `lost_pkts`, `retrans_pkts`, `drop_pkts` | int | Counters from the latest 1 s sample |
| `buffer_ms` | int | Buffer level |
| `latency_ms` | int | Negotiated/configured SRT latency |
| `active_members` | int | Connected links (1 for a single connection, running/idle members for groups) |
| `wan_links` | int | Configured WAN links |
| `reconnects` | int | |
| `last_error` | string | Last SRT error |

Stats other than `latency_ms` are zero while disconnected.

Example, fresh install with the trailer placeholder config:
```json
{"state":"unconfigured","last_error":"relay.host still has the placeholder value relay.example.com","uptime_s":1,"config_path":"/tmp/ad8/edge/config.json","id":"trailer-rx3","name":"Local SRT for D300","role":"receiver","stream":"cam-a","relay_host":"relay.example.com","relay_port":9000,"relay_api":"https://relay.example.com","output_mode":"srt","output_url":"srt://172.30.0.2:7001","srt":{"connected":false,"state":"disconnected","rtt_ms":0,"bitrate_kbps":0,"loss_pct":0,"retrans_pkts":0,"lost_pkts":0,"drop_pkts":0,"buffer_ms":0,"latency_ms":0,"active_members":0,"wan_links":1,"reconnects":0,"last_error":""},"relay_heartbeat_ok":false,"last_heartbeat_at":"","worker_running":false,"worker_starts":0,"version":"0.1.0","srt_version":"1.5.7"}
```

Example, connected receiver:
```json
{"state":"connected","last_error":"","uptime_s":19,"config_path":"/tmp/ad8/edge/config.json","id":"trailer-pve-rx1","name":"Trailer PVE Receiver","role":"receiver","stream":"cam-test","relay_host":"127.0.0.1","relay_port":19000,"relay_api":"http://127.0.0.1:18080","output_mode":"srt","output_url":"srt://172.30.0.2:17001","srt":{"connected":true,"state":"connected","rtt_ms":100,"bitrate_kbps":0,"loss_pct":0,"retrans_pkts":0,"lost_pkts":0,"drop_pkts":0,"buffer_ms":0,"latency_ms":120,"active_members":1,"wan_links":1,"reconnects":0,"last_error":""},"relay_heartbeat_ok":true,"last_heartbeat_at":"2026-12-18T00:14:01Z","worker_running":true,"worker_starts":1,"version":"0.1.0","srt_version":"1.5.7"}
```

Example, stream does not exist on the relay:
```json
{"state":"error","last_error":"srt connection rejected: srt connect: Connection setup failure: connection rejected (reject reason 1404: stream not found)", "...": "..."}
```

### GET /api/config

`200`. The saved config file as JSON (same schema as `edge/examples/*.json`), with:

- `passphrase` and `relay.token` always returned as `""`.
- `has_passphrase` (bool): a non-placeholder passphrase is saved.
- `has_token` (bool): a non-placeholder relay edge token is saved.
- `exists` (bool): the config file exists and could be parsed.

If there is no config yet, an empty object is returned with `role: "receiver"` and
`relay.srt_port: 9000` filled in. Values are as stored, so defaults are not filled in and
placeholder text from the example file is returned as-is (the UI should treat values
containing `<` or `example.com` as empty).

```json
{"id":"trailer-pve-rx1","name":"Trailer PVE Receiver","role":"receiver","stream":"cam-test","passphrase":"","relay":{"host":"127.0.0.1","srt_port":19000,"srtla_port":0,"api":"http://127.0.0.1:18080","token":"","heartbeat_ms":0},"srt":{"profile":"ultra_low_latency","latency_ms":120,"fec":"","oheadbw_pct":0,"sndbuf":0,"rcvbuf":0,"fc":0,"peer_idle_ms":0},"input":{"mode":"","zcam":{"host":"","rtsp_url":"","control":null},"sdi":{"device":"","decklink":"","v4l2":"","alsa":"","codec":"","hwaccel":"","gop_seconds":0,"fps":0},"lan":{"listen":""}},"output":{"mode":"srt","udp":"","srt_listen":"0.0.0.0:17001","decklink":""},"abr":{"enabled":false,"min_kbps":0,"max_kbps":0,"start_kbps":0,"stable_s":0,"up_interval_s":0,"step_down_pct":0,"step_up_pct":0},"wan":{"mode":"","links":null,"min_stable_ms":0,"srtla":{"binary":"","local_port":0,"ips_file":""}},"ffmpeg":"","has_passphrase":false,"has_token":true,"exists":true}
```

### PUT /api/config

Request: a config object in the `/etc/srt-edge/config.json` schema. It is merged on top of
the saved config, so **fields left out keep their saved values**. Send the fields the form edits.

- `passphrase` omitted or `""` -> the saved passphrase is kept. Same for `relay.token`.
  A saved placeholder value is not kept. There is no way to clear a saved secret through the
  API other than sending a new one (edit the file to remove one).
- `role` omitted: saved role, or `receiver` if none.
- `has_passphrase`, `has_token`, `exists` in the request are ignored.

Example (trailer receiver, local SRT output for a Kiloview D300 / VLC):
```json
{
  "id": "trailer-pve-rx1",
  "name": "Trailer PVE Receiver",
  "role": "receiver",
  "stream": "cam-test",
  "passphrase": "",
  "relay": {"host": "3.20.52.16", "srt_port": 9000, "api": "http://3.20.52.16", "token": "<paste edge token>"},
  "srt": {"profile": "ultra_low_latency", "latency_ms": 120},
  "output": {"mode": "srt", "srt_listen": "0.0.0.0:7001"}
}
```
For UDP output use `"output": {"mode": "udp", "udp": "127.0.0.1:5000"}`.

Validation (first failure wins):

| Check | Error message (example) |
|---|---|
| body is JSON object | `invalid JSON: ...`, `body must be a JSON object`, `empty body: send the config JSON` |
| `role` is `receiver` or `sender` | `role must be "receiver" or "sender" (got "proxy")` |
| `stream` non-empty, no placeholder, no spaces/`/` | `stream is required` |
| `id` matches `[A-Za-z0-9][A-Za-z0-9_.-]{0,62}` | `id may only contain ...` |
| `relay.host` non-empty, IP or hostname, no scheme/port/placeholder | `relay.host "http://x" is not a valid IP address or hostname (no http://, no port)` |
| `relay.srt_port` 0 (default 9000) or 1-65535 | `relay.srt_port 70000 is out of range (1-65535)` |
| `relay.api` empty or `http://`/`https://` URL, no placeholder | `relay.api "3.20.52.16" must be an http:// or https:// URL, e.g. http://3.20.52.16` |
| `relay.token` not a placeholder | `relay.token still has a placeholder value; enter the relay edge token` |
| `passphrase` empty or 10-79 chars, not a placeholder | `passphrase must be 10-79 characters (got 5)` |
| receiver `output.mode` `udp`/`srt`/`decklink`; `output.udp` and `output.srt_listen` are `host:port`; decklink needs `output.decklink` | `output.srt_listen "noport" must be host:port, e.g. 0.0.0.0:7001` |
| sender `input.mode` `zcam`/`sdi`/`lan` | `input.mode "x" must be zcam, sdi or lan` |
| existing agent checks (`wan.mode`, links, resolvable interfaces) | e.g. `wan.mode broadcast needs 2+ wan.links` |

Responses:

- `200`: `{"ok": true, "config": <GET /api/config view>, "status": <GET /api/status view>}`.
  The file has been written atomically (temp file in the same directory, `fsync`, rename) with
  mode `0600`, and the worker has been restarted. `status.state` is usually `connecting`
  right after the save; poll `GET /api/status`.
- `400`: `{"error": "..."}`. Nothing is saved and the worker is not restarted.
- `500`: `{"error": "cannot write ..."}` if the file cannot be written (permissions).

### POST /api/test

Request: optional candidate config (same merge rules as `PUT`, blank secrets reuse the saved
ones). Empty body tests the saved config. Nothing is saved and the worker is not touched.

Checks, in order:

1. `relay_api`: `GET <relay.api>/api/health` (if `relay.api` is empty, `http://<relay.host>`).
   OK on HTTP 200 with `ok: true`; detail includes the relay's `srt_version` and the round-trip in ms.
2. `edge_token`: `POST <relay.api>/api/edge/heartbeat` with body `{}` and
   `Authorization: Bearer <relay.token>`. The relay checks the token before the body, so
   HTTP 401/403 = wrong or missing token, HTTP 400 (`invalid edge id`) or 200 = token accepted.
   Nothing is registered on the relay.
3. `relay_srt_address`: DNS/IP resolution of `relay.host` for `relay.host:relay.srt_port`.
   SRT itself is UDP, so actual SRT reachability is shown by `GET /api/status`.

`200` (even when checks fail):
```json
{"ok": true, "checks": [{"name": "relay_api", "ok": true, "detail": "..."}, {"name": "edge_token", "ok": true, "detail": "..."}, {"name": "relay_srt_address", "ok": true, "detail": "..."}]}
```
`ok` is true only if every check passed. `400` only if the body is not valid JSON.

Examples (real output against a local relay):

Healthy:
```json
{"checks":[{"name":"relay_api","ok":true,"detail":"http://127.0.0.1:18080 reachable, libsrt 1.5.7, 1.0 ms"},{"name":"edge_token","ok":true,"detail":"edge token accepted by the relay"},{"name":"relay_srt_address","ok":true,"detail":"127.0.0.1:19000 resolves to 127.0.0.1 (SRT is UDP; reachability shows in the connection status)"}],"ok":true}
```

Wrong token:
```json
{"checks":[{"name":"relay_api","ok":true,"detail":"http://127.0.0.1:18080 reachable, libsrt 1.5.7, 0.2 ms"},{"name":"edge_token","ok":false,"detail":"relay rejected the edge token (HTTP 401)"},{"name":"relay_srt_address","ok":true,"detail":"127.0.0.1:19000 resolves to 127.0.0.1 (SRT is UDP; reachability shows in the connection status)"}],"ok":false}
```

Relay API unreachable:
```json
{"checks":[{"name":"relay_api","ok":false,"detail":"cannot reach http://127.0.0.1:9/api/health: dial tcp 127.0.0.1:9: connect: connection refused"},{"name":"edge_token","ok":false,"detail":"cannot reach http://127.0.0.1:9: dial tcp 127.0.0.1:9: connect: connection refused"},{"name":"relay_srt_address","ok":true,"detail":"127.0.0.1:19000 resolves to 127.0.0.1 (SRT is UDP; reachability shows in the connection status)"}],"ok":false}
```

If `relay.host` is empty or a placeholder and no candidate sets it:
```json
{"ok": false, "checks": [{"name": "relay_api", "ok": false, "detail": "relay.host is not set"}]}
```

### POST /api/reconnect

No body needed. Re-reads the config file, stops the worker and starts it again.

`200`: `{"ok": <bool>, "status": <GET /api/status view>}`. `ok` is false if the resulting
state is `error` or `unconfigured`.

```json
{"ok":true,"status":{"state":"connecting","last_error":"","uptime_s":54,"config_path":"/tmp/ad8/edge/config.json","id":"trailer-pve-rx1","name":"Trailer PVE Receiver","role":"receiver","stream":"cam-test","relay_host":"127.0.0.1","relay_port":19000,"relay_api":"http://127.0.0.1:18080","output_mode":"srt","output_url":"srt://172.30.0.2:17001","srt":{"connected":false,"state":"disconnected","rtt_ms":0,"bitrate_kbps":0,"loss_pct":0,"retrans_pkts":0,"lost_pkts":0,"drop_pkts":0,"buffer_ms":0,"latency_ms":120,"active_members":0,"wan_links":1,"reconnects":0,"last_error":""},"relay_heartbeat_ok":false,"last_heartbeat_at":"","worker_running":true,"worker_starts":2,"version":"0.1.0","srt_version":"1.5.7"}}
```

### Unknown /api path

`404`: `{"error": "unknown endpoint"}`

## Suggested UI flow

1. On load: `GET /api/config` and `GET /api/status`; poll `GET /api/status` every 1-2 s.
2. Prefill the form from the config; show "saved, leave blank to keep" on secret fields when
   `has_passphrase` / `has_token` is true.
3. **Test connection**: `POST /api/test` with the form values; show each check.
4. **Save & connect**: `PUT /api/config`; on 400 show `error`; on 200 keep polling status until
   `connected` or `error`.
5. **Reconnect**: `POST /api/reconnect`.

## Install

`edge/install.sh` installs `edge/web` to `/opt/srt-relay/edge/web`, installs the unit with
`-http :8080 -web /opt/srt-relay/edge/web`, makes `/etc/srt-edge` and `config.json` owned by
`srt-edge` (mode `0600`) so the UI can save, and starts the service even with a placeholder config.
`trailer-stack` `pve/install-srt.sh` does the same in CT 210 and prints
`http://<container-ip>:8080/`.
