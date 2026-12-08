#!/usr/bin/env bash

set -Eeuo pipefail

SCRIPT_NAME="${0##*/}"
ARCH="$(uname -m)"
if [[ "$ARCH" != "x86_64" ]]; then
  echo "ERROR: this builder currently supports x86_64 only (host: $ARCH)." >&2
  exit 1
fi

OUTPUT_DIR="${OUTPUT_DIR:-$PWD/artifacts/firecracker}"
ALPINE_VERSION="${ALPINE_VERSION:-3.24.4}"
ALPINE_BRANCH="${ALPINE_BRANCH:-3.24}"
FC_KERNEL_SERIES="${FC_KERNEL_SERIES:-6.1}"
ROOTFS_SIZE_GIB="${ROOTFS_SIZE_GIB:-4}"
GUEST_ALLOWED_CIDR="${GUEST_ALLOWED_CIDR:-172.16.0.0/16}"
PG_DATABASE="${PG_DATABASE:-bench}"
PG_PASSWORD="${PG_PASSWORD:-bench}"
FORCE="${FORCE:-0}"

ROOTFS_NAME="postgres-rootfs.ext4"
KERNEL_NAME="vmlinux"

# Keep credentials simple because they are written into the guest bootstrap SQL.
if [[ ! "$PG_DATABASE" =~ ^[A-Za-z_][A-Za-z0-9_]{0,62}$ ]]; then
  echo "ERROR: PG_DATABASE must be a simple PostgreSQL identifier (letters, digits, underscore)." >&2
  exit 1
fi
if [[ ! "$PG_PASSWORD" =~ ^[A-Za-z0-9._-]{1,64}$ ]]; then
  echo "ERROR: PG_PASSWORD may contain only letters, digits, dot, underscore and hyphen (1..64 chars)." >&2
  exit 1
fi
if [[ ! "$ROOTFS_SIZE_GIB" =~ ^[1-9][0-9]*$ ]]; then
  echo "ERROR: ROOTFS_SIZE_GIB must be a positive integer." >&2
  exit 1
fi
if [[ ! "$ALPINE_BRANCH" =~ ^[0-9]+\.[0-9]+$ ]]; then
  echo "ERROR: ALPINE_BRANCH must look like 3.24." >&2
  exit 1
fi
if [[ ! "$FC_KERNEL_SERIES" =~ ^[0-9]+\.[0-9]+$ ]]; then
  echo "ERROR: FC_KERNEL_SERIES must look like 6.18, 6.1 or 5.10." >&2
  exit 1
fi
GUEST_ALLOWED_CIDR="$(python3 - "$GUEST_ALLOWED_CIDR" <<'PY_CIDR'
import ipaddress
import sys
try:
    network = ipaddress.ip_network(sys.argv[1], strict=False)
except ValueError as exc:
    raise SystemExit(f"ERROR: invalid GUEST_ALLOWED_CIDR: {exc}")
if network.version != 4:
    raise SystemExit("ERROR: GUEST_ALLOWED_CIDR must be IPv4")
print(network)
PY_CIDR
)"

if [[ "$EUID" -eq 0 ]]; then
  SUDO=()
else
  if ! command -v sudo >/dev/null 2>&1; then
    echo "ERROR: sudo is required when the script is not run as root." >&2
    exit 1
  fi
  SUDO=(sudo)
fi

require_cmd() {
  command -v "$1" >/dev/null 2>&1 || {
    echo "ERROR: required command '$1' is not installed." >&2
    exit 1
  }
}

for cmd in curl python3 tar truncate mkfs.ext4 e2fsck mount umount chroot sha256sum install awk sed grep tee mktemp basename cp date; do
  require_cmd "$cmd"
done

mkdir -p "$OUTPUT_DIR"
OUTPUT_DIR="$(cd "$OUTPUT_DIR" && pwd)"
ROOTFS_IMAGE="$OUTPUT_DIR/$ROOTFS_NAME"
KERNEL_IMAGE="$OUTPUT_DIR/$KERNEL_NAME"
BUILD_DIR="$(mktemp -d "${TMPDIR:-/tmp}/envbench-fc-assets.XXXXXX")"
ROOTFS_DIR="$BUILD_DIR/rootfs"
MOUNTED_DEV=0
MOUNTED_PROC=0
MOUNTED_SYS=0

cleanup() {
  local status=$?
  set +e
  if [[ "$MOUNTED_SYS" -eq 1 ]]; then "${SUDO[@]}" umount "$ROOTFS_DIR/sys"; fi
  if [[ "$MOUNTED_PROC" -eq 1 ]]; then "${SUDO[@]}" umount "$ROOTFS_DIR/proc"; fi
  if [[ "$MOUNTED_DEV" -eq 1 ]]; then "${SUDO[@]}" umount "$ROOTFS_DIR/dev"; fi
  "${SUDO[@]}" rm -rf "$BUILD_DIR"
  exit "$status"
}
trap cleanup EXIT

if [[ "$FORCE" != "1" ]] && { [[ -e "$ROOTFS_IMAGE" ]] || [[ -e "$KERNEL_IMAGE" ]]; }; then
  cat >&2 <<MSG
ERROR: output already exists:
  $ROOTFS_IMAGE
  $KERNEL_IMAGE
Set FORCE=1 to replace existing assets, or choose another OUTPUT_DIR.
MSG
  exit 1
fi

log() { printf '\n[%s] %s\n' "$SCRIPT_NAME" "$*"; }

# -----------------------------------------------------------------------------
# 1. Download an official Firecracker CI guest kernel.
# -----------------------------------------------------------------------------
log "Finding the latest official Firecracker CI ${FC_KERNEL_SERIES}.x kernel"
S3_BASE="https://s3.amazonaws.com/spec.ccfc.min"
KERNEL_KEY="$(python3 - "$S3_BASE" "$ARCH" "$FC_KERNEL_SERIES" <<'PY'
import re
import sys
import urllib.parse
import urllib.request
import xml.etree.ElementTree as ET

base, arch, series = sys.argv[1:]

def children_by_local_name(node, name):
    return [child for child in list(node) if child.tag.rsplit('}', 1)[-1] == name]

def text_of(node, name):
    found = children_by_local_name(node, name)
    return found[0].text if found and found[0].text else None

def list_s3(params):
    token = None
    while True:
        query = dict(params)
        if token:
            query['continuation-token'] = token
        url = base + '?' + urllib.parse.urlencode(query)
        request = urllib.request.Request(url, headers={'User-Agent': 'EnvBench-rootfs-builder'})
        with urllib.request.urlopen(request, timeout=60) as response:
            root = ET.fromstring(response.read())
        yield root
        truncated = text_of(root, 'IsTruncated') == 'true'
        token = text_of(root, 'NextContinuationToken')
        if not truncated or not token:
            break

prefixes = []
for page in list_s3({'list-type': '2', 'prefix': 'firecracker-ci/', 'delimiter': '/'}):
    for common in children_by_local_name(page, 'CommonPrefixes'):
        value = text_of(common, 'Prefix')
        if value:
            prefixes.append(value)
if not prefixes:
    raise SystemExit('No Firecracker CI build prefixes were returned by S3.')
ci_prefix = sorted(prefixes)[-1]

object_prefix = f'{ci_prefix}{arch}/vmlinux-'
versions = []
pattern = re.compile(r'^vmlinux-(\d+)\.(\d+)\.(\d+)$')
for page in list_s3({'list-type': '2', 'prefix': object_prefix}):
    for content in children_by_local_name(page, 'Contents'):
        key = text_of(content, 'Key')
        if not key:
            continue
        match = pattern.match(key.rsplit('/', 1)[-1])
        if not match:
            continue
        version = tuple(int(part) for part in match.groups())
        if f'{version[0]}.{version[1]}' == series:
            versions.append((version, key))

if not versions:
    raise SystemExit(
        f'No vmlinux kernel in series {series} found in latest CI build {ci_prefix}. '
        'Try FC_KERNEL_SERIES=6.1 for an older Firecracker build, or check the kernel policy.'
    )
version, key = max(versions)
print(key)
PY
)"

KERNEL_VERSION="$(basename "$KERNEL_KEY" | sed 's/^vmlinux-//')"
log "Downloading vmlinux-$KERNEL_VERSION"
KERNEL_TMP="$BUILD_DIR/vmlinux"
curl --fail --location --retry 3 --retry-delay 2 "$S3_BASE/$KERNEL_KEY" -o "$KERNEL_TMP"
[[ -s "$KERNEL_TMP" ]] || { echo "ERROR: downloaded kernel is empty." >&2; exit 1; }

# Firecracker x86_64 expects an uncompressed ELF vmlinux; reject HTML/error files.
if command -v file >/dev/null 2>&1; then
  file "$KERNEL_TMP" | grep -q 'ELF 64-bit' || {
    echo "ERROR: downloaded kernel is not an x86_64 ELF vmlinux: $(file -b "$KERNEL_TMP")" >&2
    exit 1
  }
fi

# -----------------------------------------------------------------------------
# 2. Download and unpack Alpine minirootfs.
# -----------------------------------------------------------------------------
log "Downloading Alpine ${ALPINE_VERSION} minirootfs"
ALPINE_URL="https://dl-cdn.alpinelinux.org/alpine/v${ALPINE_BRANCH}/releases/x86_64/alpine-minirootfs-${ALPINE_VERSION}-x86_64.tar.gz"
ALPINE_TARBALL="$BUILD_DIR/alpine-minirootfs.tar.gz"
curl --fail --location --retry 3 --retry-delay 2 "$ALPINE_URL" -o "$ALPINE_TARBALL"
curl --fail --location --retry 3 --retry-delay 2 "$ALPINE_URL.sha256" -o "$ALPINE_TARBALL.sha256"
EXPECTED_ALPINE_SHA="$(awk '{print $1}' "$ALPINE_TARBALL.sha256")"
ACTUAL_ALPINE_SHA="$(sha256sum "$ALPINE_TARBALL" | awk '{print $1}')"
if [[ "$EXPECTED_ALPINE_SHA" != "$ACTUAL_ALPINE_SHA" ]]; then
  echo "ERROR: Alpine minirootfs SHA-256 mismatch." >&2
  exit 1
fi
"${SUDO[@]}" mkdir -p "$ROOTFS_DIR"
"${SUDO[@]}" tar --numeric-owner -xzf "$ALPINE_TARBALL" -C "$ROOTFS_DIR"

# Preserve the host resolver for apk inside chroot. Alpine's /etc/resolv.conf may
# be a symlink, so remove it first and write a regular file.
"${SUDO[@]}" rm -f "$ROOTFS_DIR/etc/resolv.conf"
"${SUDO[@]}" cp -L /etc/resolv.conf "$ROOTFS_DIR/etc/resolv.conf"

# Mount pseudo-filesystems needed by apk/initdb package scripts inside chroot.
"${SUDO[@]}" mount --bind /dev "$ROOTFS_DIR/dev"
MOUNTED_DEV=1
"${SUDO[@]}" mount -t proc proc "$ROOTFS_DIR/proc"
MOUNTED_PROC=1
"${SUDO[@]}" mount --bind /sys "$ROOTFS_DIR/sys"
MOUNTED_SYS=1

# initdb accepts --pwfile, so PostgreSQL's bootstrap superuser password can be
# set without starting a server or embedding credentials in SQL.
"${SUDO[@]}" mkdir -p "$ROOTFS_DIR/tmp"
printf '%s\n' "$PG_PASSWORD" | "${SUDO[@]}" tee "$ROOTFS_DIR/tmp/envbench-postgres-password" >/dev/null
"${SUDO[@]}" chmod 0600 "$ROOTFS_DIR/tmp/envbench-postgres-password"

# -----------------------------------------------------------------------------
# 3. Configure the Alpine guest: OpenRC + PostgreSQL 17 + EnvBench network.
# -----------------------------------------------------------------------------
log "Installing OpenRC, PostgreSQL 17 and guest networking tools"
"${SUDO[@]}" chroot "$ROOTFS_DIR" /bin/sh -eu -s -- \
  "$ALPINE_BRANCH" "$PG_DATABASE" "$GUEST_ALLOWED_CIDR" <<'CHROOT_SCRIPT'
  ALPINE_BRANCH="$1"
  PG_DATABASE="$2"
  GUEST_ALLOWED_CIDR="$3"

  cat > /etc/apk/repositories <<REPOS
https://dl-cdn.alpinelinux.org/alpine/v${ALPINE_BRANCH}/main
https://dl-cdn.alpinelinux.org/alpine/v${ALPINE_BRANCH}/community
REPOS
  apk update
  apk add --no-cache openrc openrc-init postgresql17 postgresql17-openrc bash iproute2 ca-certificates tzdata

  if [ ! -x /sbin/openrc-init ]; then
    echo "openrc-init was not installed by the package set" >&2
    exit 1
  fi
  ln -sf /sbin/openrc-init /sbin/init

  mkdir -p /run /tmp /var/tmp /dev/pts /dev/shm /var/log
  chmod 1777 /tmp /var/tmp

  # The guest address is derived from the MAC address assigned by EnvBench.
  # Do not keep the old static 172.16.0.2 address: multiple microVMs need unique IPs.
  mkdir -p /etc/network
  cat > /etc/network/interfaces <<"IFACES"
auto lo
iface lo inet loopback
IFACES

  # Keep the PostgreSQL data directory identical to the previous EnvBench rootfs.
  mkdir -p /var/lib/postgresql/17/data
  chown -R postgres:postgres /var/lib/postgresql
  chown postgres:postgres /tmp/envbench-postgres-password
  su postgres -s /bin/sh -c "/usr/bin/initdb -D /var/lib/postgresql/17/data --pwfile=/tmp/envbench-postgres-password --auth-local=trust --auth-host=scram-sha-256 --encoding=UTF8 --locale=C --username=postgres"

  # Configure the server for connections through the per-VM TAP interface.
  cat >> /var/lib/postgresql/17/data/postgresql.conf <<"PGCONF"
listen_addresses = '*'
port = 5432
password_encryption = scram-sha-256
shared_buffers = 64MB
effective_cache_size = 128MB
max_connections = 100
PGCONF

  cat > /var/lib/postgresql/17/data/pg_hba.conf <<PGHBA
# Local administration from the postgres account.
local all all trust
# EnvBench microVM network. Keep this in sync with FIRECRACKER_NETWORK_CIDR.
host all all ${GUEST_ALLOWED_CIDR} scram-sha-256
PGHBA

  # OpenRC service package supplies /etc/init.d/postgresql.
  if [ ! -x /etc/init.d/postgresql ]; then
    echo "postgresql OpenRC service was not installed" >&2
    exit 1
  fi
  cat > /etc/conf.d/postgresql <<"PGOPENRC"
PGDATA="/var/lib/postgresql/17/data"
PGOPENRC

  # Configure eth0 before PostgreSQL starts. This is OpenRC, not systemd.
  mkdir -p /usr/local/sbin
  chmod 0755 /usr/local/sbin
  cat > /usr/local/sbin/envbench-guest-network <<"NETWORK_HELPER"
#!/bin/bash
set -euo pipefail
iface="${1:-eth0}"
mac_file="/sys/class/net/${iface}/address"
if [[ ! -r "$mac_file" ]]; then
  echo "network interface not found: ${iface}" >&2
  exit 1
fi
mac="$(tr "[:upper:]" "[:lower:]" < "$mac_file")"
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
NETWORK_HELPER
  chmod 0755 /usr/local/sbin/envbench-guest-network

  cat > /etc/init.d/envbench-guest-network <<"OPENRC_SERVICE"
#!/sbin/openrc-run
description="Configure EnvBench Firecracker guest network"

depend() {
  need localmount
  before postgresql
}

start() {
  ebegin "Configuring EnvBench guest network"
  /usr/local/sbin/envbench-guest-network eth0
  eend $?
}
OPENRC_SERVICE
  chmod 0755 /etc/init.d/envbench-guest-network
  echo "envbench-firecracker" > /etc/hostname

  # Start a temporary local-only server to create the requested database.
  # The guest will start its normal PostgreSQL service on first boot.
  su postgres -s /bin/sh -c "/usr/bin/pg_ctl -D /var/lib/postgresql/17/data -o \"-c listen_addresses='' -c unix_socket_directories='/tmp'\" -w start"
  if [ "${PG_DATABASE}" != "postgres" ]; then
    su postgres -s /bin/sh -c "/usr/bin/createdb --host=/tmp --owner=postgres ${PG_DATABASE}"
  fi
  su postgres -s /bin/sh -c "/usr/bin/pg_ctl -D /var/lib/postgresql/17/data -m fast -w stop"
  rm -f /tmp/envbench-postgres-password

  # Minimal boot services required by the guest.
  rc-update add devfs sysinit 2>/dev/null || true
  rc-update add procfs sysinit 2>/dev/null || true
  rc-update add sysfs sysinit 2>/dev/null || true
  rc-update add dmesg sysinit 2>/dev/null || true
  rc-update add mdev sysinit 2>/dev/null || true
  rc-update add hostname boot 2>/dev/null || true
  rc-update add bootmisc boot 2>/dev/null || true
  rc-update add envbench-guest-network default
  rc-update add postgresql default

  # Do not start a login prompt on the serial console; Firecracker uses it for logs.
  rc-update del agetty.ttyS0 default 2>/dev/null || true
  rm -f /etc/init.d/agetty.ttyS0

  # Keep the guest small and remove package caches from the image.
  rm -rf /var/cache/apk/* /tmp/*
  chown -R postgres:postgres /var/lib/postgresql
CHROOT_SCRIPT

# Verify essential guest binaries and boot configuration before producing image.
"${SUDO[@]}" chroot "$ROOTFS_DIR" /bin/sh -eu -c '
  test -x /sbin/init
  test -x /etc/init.d/postgresql
  test -x /etc/init.d/envbench-guest-network
  test -x /usr/local/sbin/envbench-guest-network
  test -x /usr/bin/postgres
  test -f /var/lib/postgresql/17/data/PG_VERSION
  test "$(cat /var/lib/postgresql/17/data/PG_VERSION)" = "17"
'

# Unmount pseudo-filesystems before making the ext4 image.
"${SUDO[@]}" umount "$ROOTFS_DIR/sys"
MOUNTED_SYS=0
"${SUDO[@]}" umount "$ROOTFS_DIR/proc"
MOUNTED_PROC=0
"${SUDO[@]}" umount "$ROOTFS_DIR/dev"
MOUNTED_DEV=0

# -----------------------------------------------------------------------------
# 4. Build and verify the ext4 image.
# -----------------------------------------------------------------------------
log "Creating ${ROOTFS_SIZE_GIB} GiB ext4 rootfs image"
ROOTFS_TMP="$BUILD_DIR/$ROOTFS_NAME"
truncate -s "${ROOTFS_SIZE_GIB}G" "$ROOTFS_TMP"
"${SUDO[@]}" mkfs.ext4 -F -L ENVBENCH_ROOTFS -d "$ROOTFS_DIR" "$ROOTFS_TMP"
"${SUDO[@]}" e2fsck -fn "$ROOTFS_TMP" >/dev/null

# -----------------------------------------------------------------------------
# 5. Install artifacts and write a manifest.
# -----------------------------------------------------------------------------
log "Installing artifacts into $OUTPUT_DIR"
install -m 0644 "$KERNEL_TMP" "$KERNEL_IMAGE"
install -m 0644 "$ROOTFS_TMP" "$ROOTFS_IMAGE"

KERNEL_SHA="$(sha256sum "$KERNEL_IMAGE" | awk '{print $1}')"
ROOTFS_SHA="$(sha256sum "$ROOTFS_IMAGE" | awk '{print $1}')"
cat > "$OUTPUT_DIR/build-info.txt" <<MANIFEST
EnvBench Firecracker assets
Built at: $(date -u '+%Y-%m-%dT%H:%M:%SZ')
Architecture: $ARCH
Alpine version: $ALPINE_VERSION
Alpine branch: $ALPINE_BRANCH
PostgreSQL major: 17
Guest database: $PG_DATABASE
Guest PostgreSQL role: postgres
Guest allowed CIDR: $GUEST_ALLOWED_CIDR
Rootfs size: ${ROOTFS_SIZE_GIB} GiB
Firecracker kernel series: $FC_KERNEL_SERIES
Firecracker CI object: $KERNEL_KEY
Kernel SHA-256: $KERNEL_SHA
Rootfs SHA-256: $ROOTFS_SHA
MANIFEST

log "Build complete"
printf '\nArtifacts:\n  Kernel: %s\n  Rootfs: %s\n  Manifest: %s\n\n' \
  "$KERNEL_IMAGE" "$ROOTFS_IMAGE" "$OUTPUT_DIR/build-info.txt"
printf 'Use these EnvBench settings:\n'
printf '  FIRECRACKER_KERNEL=%s\n' "$KERNEL_IMAGE"
printf '  FIRECRACKER_ROOTFS=%s\n' "$ROOTFS_IMAGE"
printf '  FIRECRACKER_PGUSER=postgres\n'
printf '  FIRECRACKER_PGPASSWORD=%s\n' "$PG_PASSWORD"
printf '  FIRECRACKER_PGDATABASE=%s\n' "$PG_DATABASE"
printf '  FIRECRACKER_NETWORK_CIDR=%s\n' "$GUEST_ALLOWED_CIDR"
printf '\n'