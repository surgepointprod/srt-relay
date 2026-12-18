# srt-edge Local Web UI & API Contract

`srt-edge` embeds a local setup, multi-stream management, and live status/logs HTTP server on `:8080` (configurable via `-http` / `SRT_EDGE_HTTP`; set `-http off` to disable).

It serves static UI assets from `-web` / `SRT_EDGE_WEB` (defaulting to `/opt/srt-relay/edge/web` or `./edge/web`), falling back to the embedded `edge/web/index.html` when no directory is found.

> **Security note:** The local `:8080` API has **no authentication** and is intended for LAN / Tailscale use only.

---

## Multi-Stream & Backward Compatibility

A single `srt-edge` process can run **multiple independent streams/channels** simultaneously (mixing `receiver` and `sender` roles, UDP push outputs, local SRT listeners, DeckLink outputs, and different SRT profiles/latencies).

- **Multi-stream config** stores channels in `"channels": [ ... ]` in `/etc/srt-edge/config.json`.
- **Legacy single-stream configs** (with top-level `role`, `stream`, `passphrase`, `output`, `input` and no `channels`) load cleanly as a single synthesized channel (`id: "default"`).
- **Incremental live reload:** Saving a config update or editing a channel reloads **only** the channels whose effective config changed (or were added/removed/toggled). Unchanged channels stay connected with zero interruption.
- **Unconfigured startup:** If `/etc/srt-edge/config.json` is missing, contains template placeholders, or has 0 enabled channels, `srt-edge` stays running in `state: "unconfigured"` with `:8080` up—and if `relay.api` is set, it still sends heartbeats so the AWS relay GUI can configure it remotely.
- **Secret handling:** `GET /api/config` always blanks `relay.token` and every channel's `passphrase`, exposing `has_token` and per-channel `has_passphrase` booleans. On `PUT /api/config` or `PUT /api/channels/{id}`, submitting a blank secret preserves the existing saved value.

---

## Endpoints

### `GET /api/health`
Returns liveness and version info.

```json
{
  "ok": true,
  "version": "0.2.0",
  "srt_version": "1.5.7"
}
```

---

### `GET /api/status`
Returns device summary, relay heartbeat status, remote config sync status, and per-channel live SRT stats.
Legacy top-level fields (`role`, `stream`, `output_mode`, `output_url`, `srt`, `worker_running`) remain populated from the primary (first) channel for backward compatibility.

- Device `state`: `"unconfigured"` | `"connecting"` | `"connected"` | `"degraded"` (some channels connected, some not) | `"error"`
- Channel `state`: `"disabled"` | `"connecting"` | `"connected"` | `"error"`

```json
{
  "state": "connected",
  "last_error": "",
  "uptime_s": 142,
  "config_path": "/etc/srt-edge/config.json",
  "id": "trailer-pve-rx1",
  "name": "Trailer PVE Receiver",
  "role": "receiver",
  "stream": "cam-1",
  "relay_host": "3.20.52.16",
  "relay_port": 9000,
  "relay_api": "http://3.20.52.16",
  "output_mode": "udp",
  "output_url": "udp://10.19.69.140:5000",
  "srt": {
    "connected": true,
    "state": "connected",
    "rtt_ms": 48.2,
    "bitrate_kbps": 6120.4,
    "loss_pct": 0,
    "retrans_pkts": 0,
    "lost_pkts": 0,
    "drop_pkts": 0,
    "buffer_ms": 480,
    "latency_ms": 500,
    "active_members": 1,
    "wan_links": 1,
    "reconnects": 0,
    "last_error": ""
  },
  "relay_heartbeat_ok": true,
  "last_heartbeat_at": "2026-12-18T01:15:00Z",
  "config_rev": 3,
  "last_remote_config_error": "",
  "worker_running": true,
  "worker_starts": 2,
  "version": "0.2.0",
  "srt_version": "1.5.7",
  "channels": [
    {
      "id": "cam-1",
      "name": "Camera 1",
      "enabled": true,
      "role": "receiver",
      "stream": "cam-1",
      "profile": "balanced",
      "latency_ms": 500,
      "state": "connected",
      "last_error": "",
      "output_mode": "udp",
      "output_url": "udp://10.19.69.140:5000",
      "worker_running": true,
      "worker_starts": 1,
      "srt": {
        "connected": true,
        "state": "connected",
        "rtt_ms": 48.2,
        "bitrate_kbps": 6120.4,
        "loss_pct": 0,
        "retrans_pkts": 0,
        "lost_pkts": 0,
        "drop_pkts": 0,
        "buffer_ms": 480,
        "latency_ms": 500,
        "active_members": 1,
        "wan_links": 1,
        "reconnects": 0,
        "last_error": ""
      }
    },
    {
      "id": "cam-2",
      "name": "Camera 2",
      "enabled": true,
      "role": "receiver",
      "stream": "cam-2",
      "profile": "high_resilience",
      "latency_ms": 1000,
      "state": "connected",
      "last_error": "",
      "output_mode": "srt",
      "output_url": "srt://10.19.69.182:7002",
      "worker_running": true,
      "worker_starts": 1,
      "srt": {
        "connected": true,
        "state": "connected",
        "rtt_ms": 49.1,
        "bitrate_kbps": 4850.0,
        "loss_pct": 0,
        "retrans_pkts": 0,
        "lost_pkts": 0,
        "drop_pkts": 0,
        "buffer_ms": 960,
        "latency_ms": 1000,
        "active_members": 1,
        "wan_links": 1,
        "reconnects": 0,
        "last_error": ""
      }
    }
  ]
}
```

---

### `GET /api/config`
Returns the full device + `channels` configuration with secrets blanked (`relay.token: ""`, `passphrase: ""`) and `has_token` / `has_passphrase` flags set.

```json
{
  "config_rev": 3,
  "id": "trailer-pve-rx1",
  "name": "Trailer PVE Receiver",
  "passphrase": "",
  "relay": {
    "host": "3.20.52.16",
    "srt_port": 9000,
    "api": "http://3.20.52.16",
    "token": "",
    "has_token": true
  },
  "wan": {
    "mode": "single"
  },
  "channels": [
    {
      "id": "cam-1",
      "name": "Camera 1",
      "enabled": true,
      "role": "receiver",
      "stream": "cam-1",
      "has_passphrase": true,
      "profile": "balanced",
      "latency_ms": 500,
      "output": { "mode": "udp", "udp": "10.19.69.140:5000" }
    }
  ],
  "has_passphrase": true,
  "has_token": true,
  "exists": true
}
```

---

### `PUT /api/config` (alias `POST /api/config`)
Merges and validates a full or partial config update, writes `/etc/srt-edge/config.json` atomically with mode `0600`, and live-reloads **only** changed channels.

- Include `"channels": [...]` to manage multi-stream configs. Blank `passphrase` preserves the saved passphrase for the matching channel `id`. Blank `relay.token` preserves the saved token.
- Omit `"channels"` for legacy single-stream partial updates (e.g. `{"profile": "high_resilience"}`).
- Validation rejects duplicate channel IDs, duplicate enabled `output.srt_listen` ports, missing stream names, invalid host/port strings, and passphrases outside 10–79 characters (when non-empty).

**Response (`200 OK`):** `{ "ok": true, "config": <ConfigView>, "status": <StatusView> }`  
**Error (`400 Bad Request`):** `{ "error": "..." }`

---

### Channel CRUD Endpoints

#### `POST /api/channels`
Adds a single channel. Auto-generates a unique slug `id` from `stream` if `id` is omitted/blank.
- **Request body:** `ChannelConfig` JSON object.
- **Response (`201 Created`):** `{ "ok": true, "channel": <ChannelConfig>, "config": <ConfigView>, "status": <StatusView> }`
- **Errors:** `409 Conflict` if `id` already exists; `400 Bad Request` on validation failure (e.g., duplicate `srt_listen` port).

#### `PUT /api/channels/{id}`
Updates one channel by `id`. Blank `passphrase` keeps the saved passphrase. Unchanged channels stay connected.
- **Response (`200 OK`):** `{ "ok": true, "channel": <ChannelConfig>, "config": <ConfigView>, "status": <StatusView> }`
- **Errors:** `404 Not Found` if unknown `id`; `400 Bad Request` on validation failure.

#### `DELETE /api/channels/{id}`
Removes one channel and stops only its worker.
- **Response (`200 OK`):** `{ "ok": true, "config": <ConfigView>, "status": <StatusView> }`
- **Errors:** `404 Not Found` if unknown `id`.

#### `POST /api/channels/{id}/reconnect`
Stops and restarts only channel `{id}`.
- **Response (`200 OK`):** `{ "ok": true, "status": <StatusView> }`
- **Errors:** `404 Not Found` if unknown `id`.

---

### `POST /api/reconnect`
Reconnects one channel if `{"channel_id": "..."}` is passed, or reconnects all enabled channels if body is empty / `channel_id` is omitted.

---

### `POST /api/test`
Tests relay reachability without saving: checks `GET <relay.api>/api/health`, validates the edge token against `POST <relay.api>/api/edge/heartbeat`, and resolves `relay.host`.

```json
{
  "ok": true,
  "checks": [
    { "name": "relay_api", "ok": true, "detail": "http://3.20.52.16 reachable, libsrt 1.5.7, 14.2 ms" },
    { "name": "edge_token", "ok": true, "detail": "edge token accepted by the relay" },
    { "name": "relay_srt_address", "ok": true, "detail": "3.20.52.16:9000 resolves to 3.20.52.16 (...)" }
  ]
}
```

---

### `GET /api/logs`
Returns entries from the in-memory ring buffer (last 500 entries). Secrets are never logged.

**Query parameters:**
- `limit` (int, default `100`, max `500`)
- `since_seq` (uint64, default `0`) — returns entries with `seq > since_seq` in chronological order for incremental polling
- `channel` (string, optional) — filter to a specific channel ID

```json
{
  "entries": [
    {
      "seq": 14,
      "ts": "2026-12-18T01:14:22Z",
      "level": "info",
      "channel": "cam-1",
      "msg": "srt-edge 0.2.0: receiver output udp stream \"cam-1\" via 3.20.52.16:9000, profile balanced, latency 500 ms, wan single (0 link(s)), libsrt 1.5.7"
    },
    {
      "seq": 15,
      "ts": "2026-12-18T01:14:25Z",
      "level": "info",
      "msg": "remote config applied (rev 3)"
    }
  ],
  "latest_seq": 15
}
```
