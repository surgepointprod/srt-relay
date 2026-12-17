#!/usr/bin/env python3
"""Real end-to-end test: Z CAM (mock HTTP + real RTSP/H.264) -> edge agent -> impaired
"Starlink" UDP path -> SRT relay -> 2 edge receivers + 1 stock ffmpeg/libsrt subscriber,
then a multi-WAN broadcast-group sender (SDI test encode) over two independent links.

Usage: python3 tests/e2e/run_e2e.py   (from the repo root, after building ./build/relay and ./build/srt-edge)
"""
import base64, hashlib, http.cookiejar, json, os, signal, socket, subprocess, sys, tempfile, threading, time, urllib.request

ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", ".."))
E2E = os.path.join(ROOT, "tests", "e2e")
OUT = os.path.join(E2E, "results")
LOGS = os.path.join(OUT, "logs")
BIN = os.path.join(ROOT, "build")
MTX = os.path.join(E2E, ".bin", "mediamtx")
os.makedirs(LOGS, exist_ok=True)

HTTP, SRT = 18080, 19000
PASSWORD, EDGE_TOKEN = "e2e-password-1", "e2e-edge-token"
procs = []
results = {"started": time.strftime("%Y-%m-%d %H:%M:%S %Z"), "checks": [], "phases": {}}
T0 = time.time()


def log(msg):
    print(f"[{time.time() - T0:6.1f}s] {msg}", flush=True)


def check(name, ok, detail=""):
    results["checks"].append({"name": name, "ok": bool(ok), "detail": detail})
    log(("PASS " if ok else "FAIL ") + name + (f"  ({detail})" if detail else ""))


def spawn(name, args, **kw):
    f = open(os.path.join(LOGS, name + ".log"), "w")
    p = subprocess.Popen(args, stdout=f, stderr=subprocess.STDOUT, start_new_session=True, **kw)
    procs.append((name, p))
    return p


def cleanup():
    for name, p in reversed(procs):
        if p.poll() is None:
            try:
                os.killpg(p.pid, signal.SIGTERM)
            except ProcessLookupError:
                pass
    time.sleep(1)
    for name, p in procs:
        if p.poll() is None:
            try:
                os.killpg(p.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass


# ---------- HTTP helpers ----------
jar = http.cookiejar.CookieJar()
opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(jar))


def api(method, path, body=None, timeout=5):
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(f"http://127.0.0.1:{HTTP}{path}", data=data, method=method, headers={"Content-Type": "application/json"})
    try:
        with opener.open(req, timeout=timeout) as r:
            return r.status, json.loads(r.read() or b"null")
    except urllib.error.HTTPError as e:
        return e.code, json.loads(e.read() or b"null")


def get(url):
    with urllib.request.urlopen(url, timeout=5) as r:
        return json.loads(r.read())


def wait_for(fn, timeout, step=0.5):
    end = time.time() + timeout
    while time.time() < end:
        try:
            v = fn()
            if v:
                return v
        except Exception:
            pass
        time.sleep(step)
    return None


# ---------- UDP capture (receiver outputs) ----------
class Capture(threading.Thread):
    def __init__(self, port, prefix):
        super().__init__(daemon=True)
        self.sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        self.sock.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, 8 << 20)
        self.sock.bind(("127.0.0.1", port))
        self.sock.settimeout(0.2)
        self.prefix, self.phase, self.f, self.bytes = prefix, None, None, {}
        self.all = open(f"{prefix}-all.ts", "wb")
        self.lock = threading.Lock()
        self.stop = False

    def set_phase(self, phase):
        with self.lock:
            if self.f:
                self.f.close()
            self.phase = phase
            self.f = open(f"{self.prefix}-{phase}.ts", "wb") if phase else None
            self.bytes.setdefault(phase, 0)

    def run(self):
        while not self.stop:
            try:
                data = self.sock.recv(65536)
            except socket.timeout:
                continue
            with self.lock:
                self.all.write(data)
                if self.f:
                    self.f.write(data)
                    self.bytes[self.phase] += len(data)


def cc_errors(path):
    """MPEG-TS continuity-counter check: counts payload packets whose CC skips (= lost TS packets)."""
    if not os.path.exists(path):
        return None
    data = open(path, "rb").read()
    i = data.find(b"G")
    last, errs, pkts = {}, 0, 0
    while i + 188 <= len(data):
        if data[i] != 0x47:
            j = data.find(b"G", i + 1)
            if j < 0:
                break
            i = j
            continue
        p = data[i:i + 188]
        pid = ((p[1] & 0x1F) << 8) | p[2]
        afc = (p[3] >> 4) & 3
        cc = p[3] & 0xF
        disc = afc in (2, 3) and p[4] > 0 and (p[5] & 0x80)
        if pid != 0x1FFF and afc in (1, 3):
            pkts += 1
            if pid in last and not disc and cc != last[pid] and cc != (last[pid] + 1) % 16:
                errs += 1
            last[pid] = cc
        i += 188
    return {"ts_packets": pkts, "cc_errors": errs}


def first_int(s):
    for tok in s.replace(",", " ").split():
        if tok.isdigit():
            return int(tok)
    return None


def ts_report(path):
    """Decode a captured TS with ffmpeg; return dict with errors/duration/video info."""
    if not os.path.exists(path) or os.path.getsize(path) == 0:
        return {"bytes": 0, "decode_errors": None}
    dec = subprocess.run(["ffmpeg", "-v", "error", "-i", path, "-f", "null", "-"], capture_output=True, text=True)
    errs = [l for l in dec.stderr.splitlines() if l.strip()]
    pr = subprocess.run(["ffprobe", "-v", "error", "-show_entries", "stream=codec_name,codec_type,width,height,has_b_frames:format=duration",
                         "-of", "json", path], capture_output=True, text=True)
    info = json.loads(pr.stdout or "{}")
    v = [s for s in info.get("streams", []) if s.get("codec_type") == "video"]
    frames = subprocess.run(["ffprobe", "-v", "error", "-select_streams", "v:0", "-count_frames", "-show_entries", "stream=nb_read_frames",
                             "-of", "csv=p=0", path], capture_output=True, text=True).stdout.strip()
    return {"bytes": os.path.getsize(path), "decode_errors": len(errs), "first_errors": errs[:3],
            "video": v[0] if v else None, "duration_s": float(info.get("format", {}).get("duration", 0) or 0),
            "frames": first_int(frames), **(cc_errors(path) or {})}


# ---------- minimal WebSocket client ----------
def ws_frames(n, cookie):
    s = socket.create_connection(("127.0.0.1", HTTP), timeout=5)
    key = base64.b64encode(os.urandom(16)).decode()
    s.sendall((f"GET /api/ws HTTP/1.1\r\nHost: 127.0.0.1:{HTTP}\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"
               f"Sec-WebSocket-Key: {key}\r\nSec-WebSocket-Version: 13\r\nOrigin: http://127.0.0.1:{HTTP}\r\nCookie: {cookie}\r\n\r\n").encode())
    buf = b""
    while b"\r\n\r\n" not in buf:
        buf += s.recv(4096)
    head, buf = buf.split(b"\r\n\r\n", 1)
    if b" 101 " not in head.split(b"\r\n")[0]:
        raise RuntimeError(head.decode(errors="replace"))
    acc = base64.b64encode(hashlib.sha1((key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11").encode()).digest()).decode()
    assert acc.encode() in head
    out = []

    def need(k):
        nonlocal buf
        while len(buf) < k:
            buf += s.recv(65536)

    while len(out) < n:
        need(2)
        ln = buf[1] & 0x7F
        off = 2
        if ln == 126:
            need(4); ln = int.from_bytes(buf[2:4], "big"); off = 4
        elif ln == 127:
            need(10); ln = int.from_bytes(buf[2:10], "big"); off = 10
        need(off + ln)
        out.append(json.loads(buf[off:off + ln]))
        buf = buf[off + ln:]
    s.close()
    return out


def edge_config(path, cfg):
    with open(path, "w") as f:
        json.dump(cfg, f, indent=2)
    return path


def main():
    tmp = tempfile.mkdtemp(prefix="srt-e2e-")
    zlog = os.path.join(OUT, "zcam-bitrate-log.jsonl")
    if os.path.exists(zlog):
        os.remove(zlog)

    # 1. Mock Z CAM: MediaMTX RTSP server fed by a real FFmpeg H.264 encode + HTTP API mock.
    with open(os.path.join(tmp, "mediamtx.yml"), "w") as f:
        f.write("logLevel: warn\nrtspAddress: 127.0.0.1:18554\nrtpAddress: :18000\nrtcpAddress: :18001\nrtmp: no\nhls: no\nwebrtc: no\nsrt: no\napi: no\nmetrics: no\npprof: no\nplayback: no\npaths:\n  all_others:\n")
    spawn("mediamtx", [MTX, os.path.join(tmp, "mediamtx.yml")], cwd=tmp)
    time.sleep(1)
    spawn("zcam-encoder", ["ffmpeg", "-hide_banner", "-loglevel", "warning", "-re", "-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=30",
                            "-c:v", "libx264", "-preset", "veryfast", "-tune", "zerolatency",
                            "-bf", "0", "-g", "30", "-b:v", "4M", "-maxrate", "4M", "-bufsize", "2M", "-pix_fmt", "yuv420p", "-an",
                            "-f", "rtsp", "-rtsp_transport", "tcp", "rtsp://127.0.0.1:18554/live_stream"])
    spawn("mock-zcam", [sys.executable, os.path.join(E2E, "mock_zcam.py"), "--port", "18081", "--log", zlog])

    # 2. Relay.
    spawn("relay", [os.path.join(BIN, "relay"), "-http", f"127.0.0.1:{HTTP}", "-srt-port", str(SRT), "-srt-bind", "127.0.0.1",
                    "-data", os.path.join(tmp, "relay-data"), "-password", PASSWORD, "-edge-token", EDGE_TOKEN, "-web", os.path.join(ROOT, "web")])
    check("relay health", wait_for(lambda: get(f"http://127.0.0.1:{HTTP}/api/health")["ok"], 10))
    st, _ = api("POST", "/api/login", {"password": PASSWORD})
    check("dashboard login", st == 200)
    st, s = api("POST", "/api/streams", {"name": "cam-a"})
    check("create stream cam-a (default Ultra-Low Latency)", st == 201 and s["profile"] == "ultra_low_latency", s.get("profile"))
    st, _ = api("POST", "/api/streams", {"name": "cam-mw"})

    # 3. Starlink impairment proxy on the uplink (camera site Starlink).
    spawn("proxy-uplink", [sys.executable, os.path.join(E2E, "impair_proxy.py"), "--listen", "127.0.0.1:19100", "--upstream", f"127.0.0.1:{SRT}", "--ctl", "19101"])
    time.sleep(0.5)

    # 4. Edge sender (zcam mode) through the impaired path.
    sender = {"id": "cam-a-edge", "name": "Camera A", "role": "sender", "stream": "cam-a",
              "relay": {"host": "127.0.0.1", "srt_port": 19100, "api": f"http://127.0.0.1:{HTTP}", "token": EDGE_TOKEN},
              "srt": {"profile": "ultra_low_latency"},
              "input": {"mode": "zcam", "zcam": {"host": "127.0.0.1:18081", "rtsp_url": "rtsp://127.0.0.1:18554/live_stream"}},
              "abr": {"enabled": True, "min_kbps": 1500, "max_kbps": 6000, "start_kbps": 6000, "stable_s": 6, "up_interval_s": 3}}
    spawn("edge-sender", [os.path.join(BIN, "srt-edge"), "-config", edge_config(os.path.join(tmp, "sender.json"), sender)])

    # 5. Two edge receivers (trailer decoders) + one stock libsrt subscriber (ffmpeg, D300 stand-in).
    caps = []
    for i, port in ((1, 20001), (2, 20002)):
        c = Capture(port, os.path.join(OUT, f"rx{i}"))
        c.start()
        caps.append(c)
        rcfg = {"id": f"trailer-rx{i}", "role": "receiver", "stream": "cam-a",
                "relay": {"host": "127.0.0.1", "srt_port": SRT, "api": f"http://127.0.0.1:{HTTP}", "token": EDGE_TOKEN},
                "srt": {"profile": "ultra_low_latency", "latency_ms": 120, "fec": ""}, "output": {"mode": "udp", "udp": f"127.0.0.1:{port}"}}
        spawn(f"edge-rx{i}", [os.path.join(BIN, "srt-edge"), "-config", edge_config(os.path.join(tmp, f"rx{i}.json"), rcfg)])

    def stream():
        return api("GET", "/api/streams/cam-a?history=60")[1]

    ok = wait_for(lambda: (lambda s: s["uplink"] and len(s["downlinks"]) >= 2 and s["uplink"]["sample"] and s["uplink"]["sample"]["bitrate_mbps"] > 1)(stream()), 30)
    check("uplink + 2 downlinks connected and flowing", ok)
    spawn("ffmpeg-subscriber", ["ffmpeg", "-hide_banner", "-loglevel", "warning", "-analyzeduration", "3000000", "-probesize", "5000000", "-i",
                                f"srt://127.0.0.1:{SRT}?streamid=#!::r=cam-a,m=request,u=ffmpeg-d300&latency=120000&mode=caller",
                                "-map", "0", "-c", "copy", "-f", "mpegts", "-y", os.path.join(OUT, "ffmpeg-sub-all.ts")])
    time.sleep(3)

    # ---- Phase 1: clean ----
    def phase(name, profile, secs):
        get(f"http://127.0.0.1:19101/profile?name={profile}")
        for c in caps:
            c.set_phase(name)
        log(f"phase {name}: {profile} for {secs}s")
        t0 = time.time()
        time.sleep(secs)
        results["phases"][name] = {"profile": profile, "start": t0 - T0, "end": time.time() - T0}
        return t0, time.time()

    p1 = phase("p1-clean", "clean", 15)
    s1 = stream()
    results["snapshot_clean"] = s1
    up = s1["uplink"]
    check("real SRT_TRACEBSTATS on uplink (clean)", up["sample"]["packets"] > 0 and up["totals"]["packets"] > 0 and up["latency_ms"] >= 120,
          f"bitrate {up['sample']['bitrate_mbps']} Mbps, latency {up['latency_ms']} ms, fec {up['fec']!r}")
    check("uplink FEC negotiated (Ultra-Low Latency: 8x4 staircase, arq:always)", "cols:8" in up["fec"] and "arq:always" in up["fec"], up["fec"])
    paths = s1["latency_paths"]
    check("per-leg latency breakdown present for every downlink", len(paths) == len(s1["downlinks"]) >= 2 and all(p["total_ms"] > 0 for p in paths),
          "; ".join(f"{p['subscriber']}: {p['uplink_latency_ms']}+{p['uplink_rtt_ms']}/2+{p['relay_transit_ms']}+{p['downlink_latency_ms']}+{p['downlink_rtt_ms']}/2={p['total_ms']} ms" for p in paths))
    hdr = "; ".join(f"{c.name}={c.value}" for c in jar)
    frames = ws_frames(4, hdr)
    ts_seen = [f["streams"][0]["uplink"]["sample"]["t"] for f in frames if f["streams"] and f["streams"][0]["uplink"] and f["streams"][0]["uplink"]["sample"]]
    check("WebSocket pushes live 1 s stats", len(frames) == 4 and len(set(ts_seen)) >= 3, f"{len(set(ts_seen))} distinct sample timestamps in 4 frames")

    # ---- Phase 2: Starlink degraded ----
    p2 = phase("p2-degraded", "starlink_degraded", 30)
    s2 = stream()
    results["snapshot_degraded"] = s2
    pstats = get("http://127.0.0.1:19101/stats")
    results["proxy_stats_after_degraded"] = pstats
    hist = [h for h in s2["uplink"]["history"] if h["t"] / 1000 >= p2[0]]
    loss = [h["loss_pct"] for h in hist]
    retr = sum(h["retrans_pkts"] for h in hist)
    fec = sum(h["fec_recovered"] for h in hist)
    drops = sum(h["drop_pkts"] for h in hist)
    rtt = [h["rtt_ms"] for h in hist]
    up = s2["uplink"]
    an = up["analysis"]
    check("stats reflect impairment (loss, retransmits, FEC, RTT)", max(loss) > 1 and retr > 0 and max(rtt) > 30,
          f"loss avg {sum(loss)/len(loss):.2f}% peak {max(loss):.1f}%, retrans {retr}, FEC recovered {fec}, unrecovered drops {drops}, RTT {min(rtt):.0f}-{max(rtt):.0f} ms")
    codes = [i["code"] for i in an["issues"]]
    check("optimizer flags the degraded uplink", an["health"] in ("warn", "crit") and len(codes) > 0,
          f"grade {an['grade']} ({an['score']}), issues {codes}")
    rec = an["recommendation"]
    check("optimizer recommendation (ULL)", rec["profile"] == "ultra_low_latency" and rec["latency_ms"] >= 80 and rec["fec"] != "",
          f"latency {rec['latency_ms']} ms, fec {rec['fec']!r} ({rec['fec_overhead_pct']}% / ~{rec['fec_recovery_ms']} ms recovery), preset {rec['preset']}")
    dn = [d["analysis"]["health"] for d in s2["downlinks"]]
    check("downlinks stay healthy (isolates the bad Starlink)", all(h in ("good",) for h in dn), f"downlink health {dn}")

    # ---- Phase 3: cleared ----
    p3 = phase("p3-recovered", "clean", 40)
    for c in caps:
        c.set_phase(None)

    # ABR: real HTTP calls to the mock camera.
    calls = [json.loads(l) for l in open(zlog)] if os.path.exists(zlog) else []
    downs = [c for c in calls if p2[0] <= c["t"] <= p2[1] + 2]
    ups = [c for c in calls if c["t"] > p3[0]]
    seq = [c["bitrate"] // 1000 for c in calls]
    results["zcam_bitrate_calls_kbps"] = [{"t": round(c["t"] - T0, 1), "kbps": c["bitrate"] // 1000} for c in calls]
    stepped_down = len(downs) > 0 and min(c["bitrate"] for c in downs) < 6000000
    stepped_up = len(ups) >= 2 and ups[-1]["bitrate"] > ups[0]["bitrate"] - 1 and max(c["bitrate"] for c in ups) > min(c["bitrate"] for c in downs or [{"bitrate": 1}])
    check("ABR stepped Z CAM bitrate down during degradation", stepped_down, f"{len(downs)} calls, min {min([c['bitrate'] for c in downs] or [0])//1000} kbps")
    check("ABR stepped Z CAM bitrate back up after clearing", stepped_up, f"{len(ups)} calls after clear, sequence {seq}")

    # Video integrity at both edge receivers + ffmpeg subscriber.
    rep = {}
    for i in (1, 2):
        for ph in ("p1-clean", "p2-degraded", "p3-recovered"):
            rep[f"rx{i}-{ph}"] = ts_report(os.path.join(OUT, f"rx{i}-{ph}.ts"))
    results["ts_reports"] = rep
    for c in caps:
        c.all.flush()
    for i in (1, 2):
        rep[f"rx{i}-all"] = ts_report(os.path.join(OUT, f"rx{i}-all.ts"))
        r = rep[f"rx{i}-p1-clean"]
        check(f"receiver {i}: clean phase H.264 1280x720, zero lost TS packets", r["cc_errors"] == 0 and r.get("video") and r["video"]["width"] == 1280 and r["frames"] >= 0.95 * 15 * 30,
              f"{r['ts_packets']} TS pkts, {r['cc_errors']} CC errors, {r['frames']} frames")
        r = rep[f"rx{i}-p2-degraded"]
        exp = 30 * 30
        check(f"receiver {i}: stream kept flowing through ~5% burst loss + jitter", r["frames"] and r["frames"] > 0.9 * exp,
              f"{r['frames']} frames of ~{exp}, {r['cc_errors']} CC errors (lost TS packets after SRT+FEC)")
        r = rep[f"rx{i}-p3-recovered"]
        check(f"receiver {i}: recovered phase zero lost TS packets", r["cc_errors"] == 0 and r["frames"] >= 0.95 * 40 * 30, f"{r['frames']} frames, {r['cc_errors']} CC errors")
        r = rep[f"rx{i}-all"]
        check(f"receiver {i}: whole-run decode", r["frames"] and r["frames"] > 2000, f"{r['frames']} frames, {r['decode_errors']} decoder error lines, {r['cc_errors']} CC errors")
    s3 = stream()
    check("1-to-many fan-out: 3 subscribers (2 edge + stock ffmpeg)", len(s3["downlinks"]) == 3, ", ".join(d.get("user") or d["peer"] for d in s3["downlinks"]))

    # Remote tuning: push latency + preset to the edge from the API, verify the relay sees it.
    st, cfgv = api("POST", "/api/edges/cam-a-edge/config", {"latency_ms": 200})
    ok = wait_for(lambda: stream()["uplink"]["latency_ms"] == 200, 15)
    check("dashboard pushes latency to edge (reconnects at 200 ms)", st == 200 and ok, f"config v{cfgv.get('version')}")
    st, cfgv = api("POST", "/api/edges/cam-a-edge/config", {"preset": "balanced"})
    ok = wait_for(lambda: (lambda u: u["latency_ms"] == 500 and u["fec"] == "")(stream()["uplink"]), 15)
    check("one-click preset apply (Balanced: 500 ms, ARQ only)", st == 200 and ok)
    edges = api("GET", "/api/edges")[1]
    se = [e for e in edges if e["id"] == "cam-a-edge"][0]
    check("edge telemetry: Z CAM status + ABR + host stats", se["online"] and se["zcam"]["reachable"] and se["zcam"]["model"] == "e2" and se["abr"]["state"] != "",
          f"zcam {se['zcam']['model']} {se['zcam']['bitrate_kbps']} kbps, set_count {se['zcam']['set_count']}, abr {se['abr']['state']} {se['abr']['current_kbps']} kbps, cpu {se['cpu_pct']}%")

    # ---- Multi-WAN broadcast group (SDI test encode) over two links ----
    spawn("proxy-wanA", [sys.executable, os.path.join(E2E, "impair_proxy.py"), "--listen", "127.0.0.1:19200", "--upstream", f"127.0.0.1:{SRT}", "--ctl", "19201", "--profile", "heavy", "--seed", "11"])
    spawn("proxy-wanB", [sys.executable, os.path.join(E2E, "impair_proxy.py"), "--listen", "127.0.0.1:19300", "--upstream", f"127.0.0.1:{SRT}", "--ctl", "19301", "--seed", "12"])
    time.sleep(0.5)
    mw = {"id": "cam-mw-edge", "role": "sender", "stream": "cam-mw",
          "relay": {"host": "127.0.0.1", "srt_port": SRT, "api": f"http://127.0.0.1:{HTTP}", "token": EDGE_TOKEN},
          "srt": {"profile": "ultra_low_latency"},
          "input": {"mode": "sdi", "sdi": {"device": "test", "codec": "h264", "hwaccel": "none", "fps": 30, "gop_seconds": 0.5}},
          "abr": {"enabled": False, "max_kbps": 3000},
          "wan": {"mode": "broadcast", "links": [{"iface": "starlink", "source_ip": "127.0.0.1", "target": "127.0.0.1:19200"},
                                                   {"iface": "5g", "source_ip": "127.0.0.2", "target": "127.0.0.1:19300"}]}}
    spawn("edge-mw", [os.path.join(BIN, "srt-edge"), "-config", edge_config(os.path.join(tmp, "mw.json"), mw)])
    ok = wait_for(lambda: (lambda s: s["uplink"] and len(s["uplink"]["members"]) == 2)(api("GET", "/api/streams/cam-mw")[1]), 20)
    spawn("ffmpeg-mw-sub", ["ffmpeg", "-hide_banner", "-loglevel", "warning", "-analyzeduration", "3000000", "-probesize", "5000000", "-i",
                            f"srt://127.0.0.1:{SRT}?streamid=#!::r=cam-mw,m=request,u=mw-check&latency=120000&mode=caller",
                            "-map", "0", "-c", "copy", "-f", "mpegts", "-y", os.path.join(OUT, "mw-sub.ts")])
    time.sleep(16)
    smw = api("GET", "/api/streams/cam-mw?history=20")[1]
    results["snapshot_multiwan"] = smw
    u = smw["uplink"] or {"group": "", "members": []}
    mem = [(m["peer"], m["member_state"], (m.get("sample") or {}).get("loss_pct")) for m in u["members"]]
    check("relay accepted broadcast group with 2 WAN members", ok and u["group"] == "broadcast" and len(u["members"]) == 2, f"members {mem}")
    get("http://127.0.0.1:19201/profile?name=clean")
    get("http://127.0.0.1:19301/profile?name=blackhole")
    log("multi-WAN: link B blackholed")
    time.sleep(10)
    edges = api("GET", "/api/edges")[1]
    me = [e for e in edges if e["id"] == "cam-mw-edge"][0]
    results["multiwan_edge_members_after_link_loss"] = me["srt"].get("members")
    for name, p in procs:
        if name == "ffmpeg-mw-sub":
            os.killpg(p.pid, signal.SIGINT)
    time.sleep(2)
    r = ts_report(os.path.join(OUT, "mw-sub.ts"))
    results["ts_reports"]["mw-sub"] = r
    check("broadcast 1+1: zero lost TS packets with link A at heavy loss then link B dead", r["cc_errors"] == 0 and r["frames"] and r["frames"] > 600,
          f"{r['frames']} frames, {r['cc_errors']} CC errors, {r['decode_errors']} decoder error lines")
    check("SDI encode path: H.264, no B-frames", r.get("video") and r["video"]["codec_name"] == "h264" and r.get("video").get("has_b_frames") == 0, str(r.get("video")))
    check("edge reports per-link member state", me["srt"]["group"] == "broadcast" and len(me["srt"].get("members") or []) == 2,
          str([(m.get("iface"), m["state"]) for m in me["srt"].get("members") or []]))

    for name, p in procs:
        if name == "ffmpeg-subscriber":
            os.killpg(p.pid, signal.SIGINT)
    time.sleep(2)
    r = ts_report(os.path.join(OUT, "ffmpeg-sub-all.ts"))
    results["ts_reports"]["ffmpeg-sub"] = r
    check("stock ffmpeg/libsrt subscriber received decodable H.264", r.get("video") and r["frames"] and r["frames"] > 1000, f"{r['frames']} frames, {r['cc_errors']} CC errors (whole run incl. degraded phase)")


if __name__ == "__main__":
    rc = 1
    try:
        main()
        rc = 0 if all(c["ok"] for c in results["checks"]) else 1
    except Exception as e:
        import traceback
        traceback.print_exc()
        results["error"] = repr(e)
    finally:
        cleanup()
        results["passed"] = sum(c["ok"] for c in results["checks"])
        results["total"] = len(results["checks"])
        with open(os.path.join(OUT, "e2e-results.json"), "w") as f:
            json.dump(results, f, indent=2, default=str)
        log(f"{results['passed']}/{results['total']} checks passed")
    sys.exit(rc)
