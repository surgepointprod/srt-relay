#!/usr/bin/env python3
"""Mock Z CAM E2 HTTP API for end-to-end tests.

Implements the documented endpoints the edge agent uses:
  GET /info
  GET /ctrl/session
  GET /ctrl/stream_setting?index=stream1&action=query
  GET /ctrl/stream_setting?index=stream1&bitrate=<bps>
Every bitrate change is appended (with a wall-clock timestamp) to --log as JSON lines.
The RTSP video itself is served by MediaMTX, fed by a real FFmpeg H.264 encode.
"""
import argparse, json, threading, time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlparse, parse_qs

state = {"bitrate": 10000000, "width": 1280, "height": 720, "fps": 30, "venc": "h264"}
lock = threading.Lock()
LOG = None


class H(BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def reply(self, obj, code=200):
        b = json.dumps(obj).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(b)))
        self.end_headers()
        self.wfile.write(b)

    def do_GET(self):
        u = urlparse(self.path)
        q = {k: v[0] for k, v in parse_qs(u.query).items()}
        if u.path == "/info":
            return self.reply({"model": "e2", "sw": "0.98-mock", "mac": "4e:04:b8:2d:78:db", "eth_ip": "127.0.0.1", "sn": "MOCK0000001"})
        if u.path == "/ctrl/session":
            return self.reply({"code": 0, "desc": "", "msg": ""})
        if u.path == "/ctrl/stream_setting":
            if q.get("index", "stream1") != "stream1":
                return self.reply({"code": -1, "msg": "only stream1 mocked"})
            if q.get("action") == "query":
                with lock:
                    return self.reply({"code": 0, "stream1": dict(state)})
            if "bitrate" in q:
                bps = int(q["bitrate"])
                with lock:
                    state["bitrate"] = bps
                if LOG:
                    with open(LOG, "a") as f:
                        f.write(json.dumps({"t": time.time(), "bitrate": bps}) + "\n")
                return self.reply({"code": 0, "desc": "", "msg": ""})
            return self.reply({"code": -1, "msg": "unsupported"})
        self.send_error(404)


def main():
    global LOG
    ap = argparse.ArgumentParser()
    ap.add_argument("--port", type=int, default=8081)
    ap.add_argument("--log", default="")
    a = ap.parse_args()
    LOG = a.log
    ThreadingHTTPServer(("127.0.0.1", a.port), H).serve_forever()


if __name__ == "__main__":
    main()
