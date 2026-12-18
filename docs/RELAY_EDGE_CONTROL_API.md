# AWS Relay Edge State, Logging & Remote Control API

This document specifies the relay HTTP and WebSocket APIs for viewing connected `srt-edge` devices, inspecting per-channel SRT telemetry, reading live edge logs, and pushing remote configuration changes or reconnect commands **without requiring any inbound firewall ports on the edge/trailer**.

All dashboard endpoints under `/api/edges/*` use the relay's existing auth middleware (session cookie from `POST /api/login` or `Authorization: Bearer <API_TOKEN>`).

---

## How Remote Sync Works (Outbound Heartbeat Protocol)

1. `srt-edge` POSTs `POST /api/edge/heartbeat` (authenticated with `Authorization: Bearer <RELAY_EDGE_TOKEN>`) every `relay.heartbeat_ms` (default 1000 ms), **even when it has 0 channels configured** (`state: "unconfigured"`).
2. Each heartbeat carries:
   - Device summary (`id`, `name`, `state`, `last_error`, `uptime_s`, `version`, `srt_version`, `cpu_pct`, `mem_pct`, `temp_c`, `tailscale`, `config_rev`, `last_remote_config_error`)
   - Full per-channel live telemetry (`channels: ChannelTelemetry[]`)
   - Last applied sanitized config (`device_config: RemoteConfig`, no secrets)
   - Incremental log entries since the relay's last `ack_log_seq` (`logs: LogEntry[]`, up to 100 per heartbeat)
3. The relay responds with:
   - `ack_log_seq`: highest log sequence number stored by the relay
   - `desired_config`: included whenever `pending_config_rev > hb.config_rev`
   - `commands`: any queued one-shot commands (e.g. `reconnect`), drained on delivery
4. When `srt-edge` receives a newer `desired_config.config_rev`:
   - It merges blank secrets (`passphrase`, `relay.token`) with its existing local secrets
   - Validates the config
   - Writes `/etc/srt-edge/config.json` atomically (`0600`) and live-reloads **only** changed channels
   - Reports the new `config_rev` (or `last_remote_config_error` if rejected) on the next heartbeat

---

## Endpoints

### `GET /api/edges`
Returns an array of enriched `EdgeView` objects for all known edges, sorted by `id`.

### `GET /api/edges/{id}`
Returns one enriched `EdgeView` object (`404` if unknown).

```json
{
  "id": "trailer-pve-rx1",
  "name": "Trailer PVE Receiver",
  "role": "receiver",
  "stream": "cam-1",
  "version": "0.2.0",
  "srt_version": "1.5.7",
  "hostname": "srt",
  "uptime_s": 612,
  "cpu_pct": 4.2,
  "mem_pct": 18.5,
  "state": "connected",
  "last_error": "",
  "config_rev": 3,
  "last_remote_config_error": "",
  "last_seen": 1766020500123,
  "last_seen_at": "2026-12-18T01:15:00Z",
  "age_s": 0.42,
  "online": true,
  "remote": "203.0.113.10:54321",
  "pending": false,
  "pending_config_rev": 3,
  "applied_config_rev": 3,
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
      "output_mode": "udp",
      "output_url": "udp://10.19.69.140:5000",
      "worker_running": true,
      "worker_starts": 1,
      "srt": {
        "connected": true,
        "state": "connected",
        "relay": "3.20.52.16:9000",
        "latency_ms": 500,
        "wan_links": 1,
        "reconnects": 0,
        "sample": {
          "rtt_ms": 48.2,
          "bitrate_mbps": 6.12,
          "loss_pct": 0,
          "buffer_ms": 480
        }
      }
    }
  ]
}
```

> **Note:** `/api/ws` ticks (`{"type":"tick","t":...,"streams":[...],"edges":[...]}`) broadcast this exact enriched `EdgeView[]` array every second (with raw `logs` omitted from the tick payload).

---

### `GET /api/edges/{id}/config`
Returns the edge's last reported sanitized config, any still-pending `desired_config`, and revision sync status.

```json
{
  "edge_id": "trailer-pve-rx1",
  "config": {
    "config_rev": 3,
    "id": "trailer-pve-rx1",
    "name": "Trailer PVE Receiver",
    "relay": {
      "host": "3.20.52.16",
      "srt_port": 9000,
      "api": "http://3.20.52.16",
      "token": "",
      "has_token": true
    },
    "wan": { "mode": "single" },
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
    ]
  },
  "applied_config_rev": 3,
  "pending_config_rev": 3,
  "last_remote_config_error": ""
}
```

---

### `PUT /api/edges/{id}/config`
Validates and queues a desired full `RemoteConfig` update for the edge, incrementing `pending_config_rev` and persisting it in the relay's `state.json`.

- Leaving `passphrase` blank on a channel preserves the edge's existing saved passphrase for that channel `id`.
- Leaving `relay.token` blank preserves the edge's existing saved token.
- The response **never** echoes back submitted secrets.

**Request body:**
```json
{
  "name": "Trailer PVE Receiver",
  "relay": { "host": "3.20.52.16", "srt_port": 9000, "api": "http://3.20.52.16" },
  "channels": [
    {
      "id": "cam-1",
      "name": "Camera 1",
      "enabled": true,
      "role": "receiver",
      "stream": "cam-1",
      "profile": "high_resilience",
      "latency_ms": 1000,
      "output": { "mode": "udp", "udp": "10.19.69.140:5000" }
    },
    {
      "id": "cam-2",
      "name": "Camera 2",
      "enabled": true,
      "role": "receiver",
      "stream": "cam-2",
      "passphrase": "optional-new-passphrase",
      "profile": "balanced",
      "output": { "mode": "srt", "srt_listen": "0.0.0.0:7002" }
    }
  ]
}
```

**Response (`200 OK`):**
```json
{
  "ok": true,
  "pending_config_rev": 4,
  "desired_config": { "...sanitized RemoteConfig..." }
}
```

**Errors:** `400 Bad Request` on validation failure (e.g. duplicate channel ID, duplicate `srt_listen` port, invalid stream/passphrase); `404 Not Found` if unknown edge.

> **UI sync guidance:** After `PUT /api/edges/{id}/config`, show a "Syncing (rev 4)..." indicator while `pending_config_rev > applied_config_rev`. Once the edge's next heartbeat reports `applied_config_rev == pending_config_rev` (typically within ~1–2s), clear the indicator. If `last_remote_config_error` becomes non-empty, display it to the operator.

---

### `POST /api/edges/{id}/reconnect`
Queues a reconnect command for the edge, delivered on the next heartbeat.

**Request body (optional):**
```json
{ "channel_id": "cam-2" }
```
Omit `channel_id` (or send `{}`) to reconnect all enabled channels on that edge.

**Response (`200 OK`):**
```json
{
  "ok": true,
  "command_id": "cmd-a1b2c3d4e5f6",
  "channel_id": "cam-2"
}
```

---

### `GET /api/edges/{id}/logs`
Returns entries from the relay's per-edge in-memory log ring buffer (last 500 entries shipped via heartbeat).

**Query parameters:**
- `limit` (int, default `100`, max `500`)
- `since_seq` (uint64, default `0`)
- `channel` (string, optional)

**Response (`200 OK`):**
```json
{
  "edge_id": "trailer-pve-rx1",
  "entries": [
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

---

### Legacy `POST /api/edges/{id}/config`
Kept for backward compatibility with single-stream live SRT tuning patches (`preset`, `latency_ms`, `fec`, `oheadbw_pct`, `abr`, `multi_wan`).
