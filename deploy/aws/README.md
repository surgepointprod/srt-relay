# AWS deployment

One EC2 instance with an Elastic IP runs the relay (host networking, UDP SRT), Caddy (HTTPS + WebSocket for the dashboard) and,
optionally, an SRTLA receiver. Region default `us-east-1` (closest to Raleigh); for Starbase, TX shows use `us-east-2` or a
Dallas Local Zone (`us-east-1-dfw-2a`; Local Zones need opting in and offer fewer instance types). Put the relay closest to the
camera uplink: Starlink traffic exits at the nearest ground-station PoP, so the Starlink-to-AWS RTT matters most.

## 1. Infrastructure (Terraform)

```bash
cd deploy/aws/terraform
cp terraform.tfvars.example terraform.tfvars    # region, key pair, your SSH /32
terraform init && terraform apply
terraform output public_ip
```

Creates: security group (UDP 9000 shared SRT listener, UDP 9001-9100 fixed per-stream ports, UDP 5000 SRTLA, TCP 80/443, optional SSH),
Ubuntu 24.04 `c7i.large` with a 20 GB encrypted gp3 root volume, IMDSv2, Elastic IP. cloud-init installs Docker, raises UDP socket
buffer limits (32 MB) and optionally clones the repo (`repo_url`; the repo is private, so use a read-only deploy key or token).
Point a DNS A record (e.g. `relay.surgepointproductions.com`) at the Elastic IP so Caddy can get a certificate.

## 2. Services (Docker Compose)

```bash
ssh ubuntu@<elastic ip>
cd /opt/srt-relay/deploy/aws        # or rsync the repo there
cp .env.example .env && nano .env   # RELAY_DOMAIN, RELAY_PUBLIC_HOST, RELAY_PASSWORD, RELAY_EDGE_TOKEN
docker compose up -d --build
docker compose --profile srtla up -d --build    # optional SRTLA receiver on UDP 5000 (set RELAY_SRTLA_PORT=5000)
docker compose logs -f relay
```

- `relay`: image from `deploy/aws/Dockerfile` (libsrt 1.5.7 with bonding, ~95 MB), state in the `relay-data` volume, HTTP on
  127.0.0.1:8080 only.
- `caddy`: HTTPS for `RELAY_DOMAIN` (automatic Let's Encrypt), proxies the dashboard, API and `/api/ws`. With `RELAY_DOMAIN=:80`
  it serves plain HTTP (testing only: the dashboard password would cross the internet in clear text).
- `srtla-rec`: BELABOX `srtla_rec 5000 127.0.0.1 9000`.

Updating: `git pull && docker compose up -d --build`. Stream definitions and edge configs survive restarts; dashboard sessions do not.

## 3. Cost estimate (us-east-1 on-demand list prices, check the AWS calculator before committing)

| Item | Rate | Per month (24/7) |
|---|---|---|
| c7i.large | ~$0.089/h | ~$65 |
| Public IPv4 (Elastic IP) | $0.005/h | ~$3.60 |
| 20 GB gp3 | $0.08/GB-month | ~$1.60 |
| Data in (cameras -> AWS) | free | $0 |
| Data out (AWS -> trailer) | ~$0.09/GB after the first 100 GB/month | see below |

Egress dominates during shows: one 10 Mbps subscriber = 4.5 GB/hour. Example: 3 cameras at 8 Mbps, each to 2 trailer decoders, for a
6-hour show day = 3 x 2 x 3.6 GB/h x 6 h = ~130 GB = ~$3-12 depending on the free tier. Broadcast 1+1 doubles only the **uplink** (free).
Stop the instance between shows (`aws ec2 stop-instances`): you then pay only the EIP and the volume (~$5/month). A `c7i.large` relays
well over 500 Mbps; a `t3.small` (~$15/month) works for 1-3 streams but CPU credits can throttle under sustained load.
