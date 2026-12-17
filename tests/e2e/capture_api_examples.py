#!/usr/bin/env python3
"""Run a real local relay + edges (mock Z CAM, broadcast 1+1 group, receiver) and capture
real API / WebSocket responses into docs/examples/ for docs/WEB_API.md and the web dashboard.

Usage: python3 tests/e2e/capture_api_examples.py  (after building ./build/relay and ./build/srt-edge)
"""
import json, os, sys, tempfile, time
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import run_e2e as e

DOCS = os.path.join(e.ROOT, "docs", "examples")
os.makedirs(DOCS, exist_ok=True)


def save(name, obj):
    with open(os.path.join(DOCS, name + ".json"), "w") as f:
        json.dump(obj, f, indent=2)
        f.write("\n")
    print("wrote", name)


def trim(sv, n=3):
    """Keep only the newest n history samples so examples stay readable."""
    for c in ([sv.get("uplink")] if sv.get("uplink") else []) + sv.get("downlinks", []):
        if c and c.get("history"):
            c["history"] = c["history"][-n:]
    return sv


def main():
    tmp = tempfile.mkdtemp(prefix="srt-api-")
    with open(os.path.join(tmp, "mediamtx.yml"), "w") as f:
        f.write("logLevel: warn\nrtspAddress: 127.0.0.1:18554\nrtpAddress: :18000\nrtcpAddress: :18001\nrtmp: no\nhls: no\nwebrtc: no\nsrt: no\napi: no\nmetrics: no\npprof: no\nplayback: no\npaths:\n  all_others:\n")
    e.spawn("mediamtx", [e.MTX, os.path.join(tmp, "mediamtx.yml")], cwd=tmp)
    time.sleep(1)
    e.spawn("zcam-encoder", ["ffmpeg", "-hide_banner", "-loglevel", "warning", "-re", "-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=30",
                             "-c:v", "libx264", "-preset", "veryfast", "-tune", "zerolatency", "-bf", "0", "-g", "30", "-b:v", "4M",
                             "-maxrate", "4M", "-bufsize", "2M", "-pix_fmt", "yuv420p", "-an", "-f", "rtsp", "-rtsp_transport", "tcp",
                             "rtsp://127.0.0.1:18554/live_stream"])
    e.spawn("mock-zcam", [sys.executable, os.path.join(e.E2E, "mock_zcam.py"), "--port", "18081", "--log", os.path.join(tmp, "z.jsonl")])
    e.spawn("relay", [os.path.join(e.BIN, "relay"), "-http", f"127.0.0.1:{e.HTTP}", "-srt-port", str(e.SRT), "-srt-bind", "127.0.0.1",
                      "-data", os.path.join(tmp, "relay-data"), "-password", e.PASSWORD, "-edge-token", e.EDGE_TOKEN,
                      "-web", os.path.join(e.ROOT, "web"), "-public-host", "relay.example.com"])
    assert e.wait_for(lambda: e.get(f"http://127.0.0.1:{e.HTTP}/api/health")["ok"], 10)
    save("health", e.get(f"http://127.0.0.1:{e.HTTP}/api/health"))
    save("session-before-login", e.api("GET", "/api/session")[1])
    save("login-wrong-password", e.api("POST", "/api/login", {"password": "nope"})[1])
    save("unauthorized", e.api("GET", "/api/streams")[1])
    save("login", e.api("POST", "/api/login", {"password": e.PASSWORD})[1])
    save("session", e.api("GET", "/api/session")[1])
    save("info", e.api("GET", "/api/info")[1])
    save("create-stream", e.api("POST", "/api/streams", {"name": "cam-a", "passphrase": "correct-horse-42"})[1])
    save("create-stream-conflict", e.api("POST", "/api/streams", {"name": "cam-a"})[1])
    e.api("POST", "/api/streams", {"name": "cam-mw"})
    save("stream-urls", e.api("GET", "/api/streams/cam-a/urls")[1])

    e.spawn("proxy-uplink", [sys.executable, os.path.join(e.E2E, "impair_proxy.py"), "--listen", "127.0.0.1:19100",
                             "--upstream", f"127.0.0.1:{e.SRT}", "--ctl", "19101", "--profile", "starlink_degraded", "--seed", "5"])
    time.sleep(0.5)
    common = {"api": f"http://127.0.0.1:{e.HTTP}", "token": e.EDGE_TOKEN}
    sender = {"id": "cam-a-edge", "name": "Camera A", "role": "sender", "stream": "cam-a", "passphrase": "correct-horse-42",
              "relay": dict(host="127.0.0.1", srt_port=19100, **common), "srt": {"profile": "ultra_low_latency"},
              "input": {"mode": "zcam", "zcam": {"host": "127.0.0.1:18081", "rtsp_url": "rtsp://127.0.0.1:18554/live_stream"}},
              "abr": {"enabled": True, "min_kbps": 1500, "max_kbps": 6000, "start_kbps": 6000, "stable_s": 6, "up_interval_s": 3}}
    rx = {"id": "trailer-rx1", "name": "Trailer decoder", "role": "receiver", "stream": "cam-a", "passphrase": "correct-horse-42",
          "relay": dict(host="127.0.0.1", srt_port=e.SRT, **common), "srt": {"profile": "ultra_low_latency", "latency_ms": 120, "fec": ""},
          "output": {"mode": "udp", "udp": "127.0.0.1:20009"}}
    mw = {"id": "cam-mw-edge", "name": "Camera MW", "role": "sender", "stream": "cam-mw",
          "relay": dict(host="127.0.0.1", srt_port=e.SRT, **common), "srt": {"profile": "ultra_low_latency"},
          "input": {"mode": "sdi", "sdi": {"device": "test", "codec": "h264", "hwaccel": "none", "fps": 30, "gop_seconds": 0.5}},
          "abr": {"enabled": False, "max_kbps": 3000},
          "wan": {"mode": "broadcast", "links": [{"iface": "starlink", "source_ip": "127.0.0.1"}, {"iface": "5g", "source_ip": "127.0.0.2"}]}}
    for name, cfg in (("edge-sender", sender), ("edge-rx", rx), ("edge-mw", mw)):
        e.spawn(name, [os.path.join(e.BIN, "srt-edge"), "-config", e.edge_config(os.path.join(tmp, name + ".json"), cfg)])

    ok = e.wait_for(lambda: (lambda s: s.get("uplink") and s["downlinks"] and s["uplink"].get("sample"))(e.api("GET", "/api/streams/cam-a")[1]), 30)
    ok2 = e.wait_for(lambda: (lambda s: s.get("uplink") and len(s["uplink"].get("members") or []) == 2)(e.api("GET", "/api/streams/cam-mw")[1]), 30)
    print("flowing", bool(ok), bool(ok2))
    time.sleep(20)  # let the degraded Starlink profile build up stats and optimizer findings
    save("streams", [trim(s, 2) for s in e.api("GET", "/api/streams")[1]])
    save("stream-detail", trim(e.api("GET", "/api/streams/cam-a?history=5")[1], 5))
    save("stream-detail-broadcast-group", trim(e.api("GET", "/api/streams/cam-mw?history=3")[1], 3))
    save("edges", e.api("GET", "/api/edges")[1])
    save("edge-config-latency", e.api("POST", "/api/edges/cam-a-edge/config", {"latency_ms": 200})[1])
    save("edge-config-abr", e.api("POST", "/api/edges/cam-a-edge/config", {"abr": {"enabled": True, "min_kbps": 2000, "max_kbps": 8000}})[1])
    save("edge-config-fec-on-broadcast-refused", e.api("POST", "/api/edges/cam-mw-edge/config", {"fec": "fec,cols:8,rows:4,layout:staircase,arq:always"})[1])
    save("set-profile", e.api("POST", "/api/streams/cam-a/profile", {"profile": "high_resilience"})[1])
    cookie = "; ".join(f"{c.name}={c.value}" for c in e.jar)
    frames = e.ws_frames(2, cookie)
    for fr in frames:
        fr["streams"] = [trim(s, 3) for s in fr["streams"]]
    save("ws-tick", frames[-1])
    save("delete-stream-missing", e.api("DELETE", "/api/streams/does-not-exist")[1])
    save("logout", e.api("POST", "/api/logout")[1])


if __name__ == "__main__":
    try:
        main()
    finally:
        e.cleanup()
