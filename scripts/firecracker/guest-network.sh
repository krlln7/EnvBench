#!/usr/bin/env bash
# Configure eth0 using the guest IPv4 address encoded in the Firecracker MAC.
# Example: 06:00:AC:10:00:02 -> 172.16.0.2/30, gateway 172.16.0.1.
set -euo pipefail

iface="${1:-eth0}"
mac_file="/sys/class/net/${iface}/address"
if [[ ! -r "$mac_file" ]]; then
  echo "network interface not found: ${iface}" >&2
  exit 1
fi

mac="$(tr '[:upper:]' '[:lower:]' < "$mac_file")"
if [[ ! "$mac" =~ ^06:00:([0-9a-f]{2}):([0-9a-f]{2}):([0-9a-f]{2}):([0-9a-f]{2})$ ]]; then
  echo "unexpected Firecracker MAC address: ${mac}" >&2
  exit 1
fi

a=$((16#${BASH_REMATCH[1]}))
b=$((16#${BASH_REMATCH[2]}))
c=$((16#${BASH_REMATCH[3]}))
d=$((16#${BASH_REMATCH[4]}))

guest_value=$(( (a << 24) | (b << 16) | (c << 8) | d ))
if (( guest_value < 2 )); then
  echo "invalid guest IPv4 address encoded in MAC: ${mac}" >&2
  exit 1
fi
host_value=$((guest_value - 1))

guest_ip="$(( (guest_value >> 24) & 255 )).$(( (guest_value >> 16) & 255 )).$(( (guest_value >> 8) & 255 )).$(( guest_value & 255 ))"
host_ip="$(( (host_value >> 24) & 255 )).$(( (host_value >> 16) & 255 )).$(( (host_value >> 8) & 255 )).$(( host_value & 255 ))"

ip link set dev "$iface" up
ip address replace "${guest_ip}/30" dev "$iface"
ip route replace default via "$host_ip" dev "$iface"
