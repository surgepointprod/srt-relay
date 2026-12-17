#!/usr/bin/env python3
"""SRTLA end-to-end: srt-edge (SDI test encode, wan.mode=srtla over 2 source IPs) -> srtla_send -> srtla_rec -> relay
-> stock ffmpeg subscriber. Needs BELABOX srtla binaries: SRTLA_BIN_DIR (default /usr/local/bin).

Usage: SRTLA_BIN_DIR=/path/to/srtla python3 tests/e2e/run_srtla.py
"""
import json, os, sys, tempfile, time
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import run_e2e as e

BIN_DIR = os.environ.get("SRTLA_BIN_DIR", "/usr/local/bin")


def main():
    tmp = tempfile.mkdtemp(prefix="srtla-")
    e.spawn("relay", [os.path.join(e.BIN, "relay"), "-http", f"127.0.0.1:{e.HTTP}", "-srt-port", str(e.SRT), "-srt-bind", "127.0.0.1",
                      "-data", os.path.join(tmp, "d"), "-password", e.PASSWORD, "-edge-token", e.EDGE_TOKEN, "-srtla-port", "15000"])
    e.check("relay health", e.wait_for(lambda: e.get(f"http://127.0.0.1:{e.HTTP}/api/health")["ok"], 10))
    e.api("POST", "/api/login", {"password": e.PASSWORD})
    e.api("POST", "/api/streams", {"name": "cam-la"})
    e.spawn("srtla-rec", [os.path.join(BIN_DIR, "srtla_rec"), "15000", "127.0.0.1", str(e.SRT)])
    time.sleep(0.5)
    cfg = {"id": "cam-la-edge", "role": "sender", "stream": "cam-la",
           "relay": {"host": "127.0.0.1", "srt_port": e.SRT, "srtla_port": 15000, "api": f"http://127.0.0.1:{e.HTTP}", "token": e.EDGE_TOKEN},
           "srt": {"profile": "ultra_low_latency", "fec": ""},
           "input": {"mode": "sdi", "sdi": {"device": "test", "codec": "h264", "hwaccel": "none", "fps": 30, "gop_seconds": 0.5}},
           "abr": {"enabled": False, "max_kbps": 3000},
           "wan": {"mode": "srtla", "links": [{"iface": "starlink", "source_ip": "127.0.0.1"}, {"iface": "5g", "source_ip": "127.0.0.2"}],
                   "srtla": {"binary": os.path.join(BIN_DIR, "srtla_send"), "local_port": 16000, "ips_file": os.path.join(tmp, "ips")}}}
    e.spawn("edge-srtla", [os.path.join(e.BIN, "srt-edge"), "-config", e.edge_config(os.path.join(tmp, "la.json"), cfg)])
    ok = e.wait_for(lambda: (lambda s: s.get("uplink") and s["uplink"].get("sample") and s["uplink"]["sample"]["bitrate_mbps"] > 0.5)(e.api("GET", "/api/streams/cam-la")[1]), 30)
    e.check("relay receives the stream via srtla_send -> srtla_rec", ok)
    out = os.path.join(e.OUT, "srtla-sub.ts")
    e.spawn("ffmpeg-srtla-sub", ["ffmpeg", "-hide_banner", "-loglevel", "warning", "-i",
                                 f"srt://127.0.0.1:{e.SRT}?streamid=#!::r=cam-la,m=request,u=check&latency=120000&mode=caller",
                                 "-map", "0:v", "-c", "copy", "-t", "15", "-f", "mpegts", "-y", out])
    time.sleep(18)
    r = e.ts_report(out)
    e.check("SRTLA: decodable H.264 at the subscriber", r.get("video") and r.get("frames", 0) > 300,
            f"{r.get('frames')} frames, {r.get('cc_errors')} CC errors, {r.get('decode_errors')} decoder error lines")
    edges = e.api("GET", "/api/edges")[1]
    se = [x for x in edges if x["id"] == "cam-la-edge"]
    e.check("edge reports srtla mode with 2 links", se and se[0]["srt"].get("group") == "srtla" and se[0]["srt"]["wan_links"] == 2,
            json.dumps(se[0]["srt"].get("members")) if se else "no edge")
    with open(os.path.join(tmp, "ips")) as f:
        e.check("srtla IP list file written from wan.links", f.read().split() == ["127.0.0.1", "127.0.0.2"])
    passed = sum(1 for c in e.results["checks"] if c["ok"])
    e.log(f"{passed}/{len(e.results['checks'])} checks passed")
    return passed == len(e.results["checks"])


if __name__ == "__main__":
    try:
        ok = main()
    finally:
        e.cleanup()
    sys.exit(0 if ok else 1)
