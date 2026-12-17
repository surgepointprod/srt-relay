#!/usr/bin/env python3
"""UDP impairment proxy that emulates Starlink path degradation for SRT tests.

client --UDP--> [listen] proxy [upstream] --UDP--> relay

Impairments (both directions, per profile):
  * Gilbert-Elliott two-state burst loss (good/bad states)
  * base one-way delay plus random delay spikes (handoff-style), applied FIFO so packets
    queue behind a spike the way they do on a real congested/reconfiguring link.
Control: HTTP on --ctl (GET /profile?name=clean|starlink_degraded|blackhole, GET /stats).
"""
import argparse, asyncio, heapq, json, random, threading, time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlparse, parse_qs

PROFILES = {
    # loss_good, loss_bad, p_good_to_bad, p_bad_to_good, base_ms, spike_prob_per_s, spike_min_ms, spike_max_ms, spike_len_s
    "clean": dict(lg=0.0, lb=0.0, pgb=0.0, pbg=1.0, base=10, sp=0.0, smin=0, smax=0, slen=0),
    "starlink_degraded": dict(lg=0.005, lb=0.5, pgb=0.012, pbg=0.12, base=20, sp=0.6, smin=40, smax=120, slen=0.4),
    "heavy": dict(lg=0.02, lb=0.6, pgb=0.03, pbg=0.15, base=25, sp=1.0, smin=60, smax=150, slen=0.6),
    "blackhole": dict(lg=1.0, lb=1.0, pgb=0.0, pbg=1.0, base=10, sp=0.0, smin=0, smax=0, slen=0),
}


class Dir:
    def __init__(self, name):
        self.name = name
        self.bad = False
        self.spike_until = 0.0
        self.spike_ms = 0.0
        self.last_release = 0.0
        self.sent = self.dropped = 0


class Proxy:
    def __init__(self, listen, upstream, profile):
        self.listen, self.upstream = listen, upstream
        self.p = PROFILES[profile]
        self.pname = profile
        self.client = None
        self.up = Dir("up")
        self.down = Dir("down")
        self.q = []
        self.seq = 0
        self.lock = threading.Lock()

    def set_profile(self, name):
        with self.lock:
            self.p = PROFILES[name]
            self.pname = name

    def impair(self, d, now):
        p = self.p
        # Gilbert-Elliott state transition per packet.
        if d.bad:
            if random.random() < p["pbg"]:
                d.bad = False
        elif random.random() < p["pgb"]:
            d.bad = True
        if random.random() < (p["lb"] if d.bad else p["lg"]):
            d.dropped += 1
            return None
        # Delay spikes (Starlink handoff / reconfiguration style).
        if now >= d.spike_until and p["sp"] > 0 and random.random() < p["sp"] / 1000.0:
            d.spike_ms = random.uniform(p["smin"], p["smax"])
            d.spike_until = now + p["slen"]
        extra = d.spike_ms if now < d.spike_until else 0.0
        t = now + (p["base"] + extra) / 1000.0
        t = max(t, d.last_release)  # FIFO: no reordering
        d.last_release = t
        d.sent += 1
        return t

    async def run(self):
        loop = asyncio.get_running_loop()
        proxy = self

        class Front(asyncio.DatagramProtocol):
            def connection_made(self, tr):
                proxy.front = tr

            def datagram_received(self, data, addr):
                proxy.client = addr
                with proxy.lock:
                    t = proxy.impair(proxy.up, time.monotonic())
                if t is not None:
                    proxy.push(t, "up", data)

        class Back(asyncio.DatagramProtocol):
            def connection_made(self, tr):
                proxy.back = tr

            def datagram_received(self, data, addr):
                with proxy.lock:
                    t = proxy.impair(proxy.down, time.monotonic())
                if t is not None:
                    proxy.push(t, "down", data)

        lh, lp = self.listen.rsplit(":", 1)
        uh, up = self.upstream.rsplit(":", 1)
        await loop.create_datagram_endpoint(Front, local_addr=(lh, int(lp)))
        await loop.create_datagram_endpoint(Back, remote_addr=(uh, int(up)))
        while True:
            now = time.monotonic()
            while self.q and self.q[0][0] <= now:
                _, _, d, data = heapq.heappop(self.q)
                if d == "up":
                    self.back.sendto(data)
                elif self.client:
                    self.front.sendto(data, self.client)
            await asyncio.sleep(0.0005)

    def push(self, t, d, data):
        self.seq += 1
        heapq.heappush(self.q, (t, self.seq, d, data))


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--listen", required=True)
    ap.add_argument("--upstream", required=True)
    ap.add_argument("--ctl", type=int, required=True)
    ap.add_argument("--profile", default="clean")
    ap.add_argument("--seed", type=int, default=7)
    a = ap.parse_args()
    random.seed(a.seed)
    px = Proxy(a.listen, a.upstream, a.profile)

    class C(BaseHTTPRequestHandler):
        def log_message(self, *x):
            pass

        def do_GET(self):
            u = urlparse(self.path)
            q = {k: v[0] for k, v in parse_qs(u.query).items()}
            if u.path == "/profile" and q.get("name") in PROFILES:
                px.set_profile(q["name"])
            body = json.dumps({"profile": px.pname, "up": vars(px.up), "down": vars(px.down)}).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(body)

    threading.Thread(target=ThreadingHTTPServer(("127.0.0.1", a.ctl), C).serve_forever, daemon=True).start()
    asyncio.run(px.run())


if __name__ == "__main__":
    main()
