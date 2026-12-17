#!/usr/bin/env bash
# Source-based policy routing so each WAN (Starlink, 5G, second Starlink) carries only the SRT packets
# whose source IP belongs to it. srt-edge binds every group member / SRTLA link to its interface's IP;
# without these rules Linux would send all of them out of the default route.
#   srt-edge-routing up|down     (reads WAN_LINKS from /etc/srt-edge/routing.env)
# WAN_LINKS="eth1:101 wwan0:102"  -> interface:table pairs
set -euo pipefail
[ -f /etc/srt-edge/routing.env ] && . /etc/srt-edge/routing.env
ACTION="${1:-up}"
for pair in ${WAN_LINKS:-}; do
  IF="${pair%%:*}"; TABLE="${pair##*:}"
  ip -4 rule del table "$TABLE" 2>/dev/null || true
  ip -4 route flush table "$TABLE" 2>/dev/null || true
  [ "$ACTION" = down ] && continue
  SRC=$(ip -4 -o addr show dev "$IF" | awk '{print $4}' | cut -d/ -f1 | head -1)
  NET=$(ip -4 route show dev "$IF" scope link | awk '{print $1}' | head -1)
  GW=$(ip -4 route show default dev "$IF" | awk '/via/ {print $3}' | head -1)
  if [ -z "$SRC" ]; then echo "$IF: no IPv4 address, skipped"; continue; fi
  [ -n "$NET" ] && ip -4 route add "$NET" dev "$IF" src "$SRC" table "$TABLE"
  if [ -n "$GW" ]; then
    ip -4 route add default via "$GW" dev "$IF" src "$SRC" table "$TABLE"
  else
    ip -4 route add default dev "$IF" src "$SRC" table "$TABLE"   # point-to-point (e.g. wwan0 raw-ip)
  fi
  ip -4 rule add from "$SRC" table "$TABLE" priority "$TABLE"
  echo "$IF: from $SRC -> table $TABLE via ${GW:-direct}"
done
