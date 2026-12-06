# Firecracker adapter

The adapter starts one Firecracker microVM per benchmark environment. It uses the
existing `DatabaseAdapter` contract and does not change scenario execution.

## Architecture classification

`logical-restore/own-kernel/self-hosted`

- State acquisition: the common engine restores the logical PostgreSQL dump inside
  the guest (the same `dump` state kind used by Docker).
- Compute isolation: each environment runs in a separate microVM with its own guest
  kernel.
- Provisioning: Firecracker, kernel, rootfs and host networking are managed locally.

This makes Firecracker the `own-kernel` counterpart to the Docker adapter. The
adapter does not implement DB-level branching or CoW snapshots of PostgreSQL data.

## Host prerequisites

- Linux host with KVM enabled and read/write access to `/dev/kvm`.
- Firecracker binary in `PATH` or configured through `FIRECRACKER_BIN`.
- A compatible uncompressed Linux kernel image and an ext4 rootfs image.
- `ip` from `iproute2` and `cp` from GNU coreutils.
- `pg_dump` on the host for scenario S5; `psql` is already required by the common
  engine to restore SQL dumps and run mutations.
- Permission to create TAP devices and configure their addresses (`CAP_NET_ADMIN`,
  or run EnvBench with sufficient privileges).

Firecracker's official getting-started guide documents the KVM, kernel/rootfs and
TAP requirements:
https://github.com/firecracker-microvm/firecracker/blob/main/docs/getting-started.md

The adapter uses Firecracker's documented `--config-file` startup mode rather than
sending the same pre-boot configuration through several API requests:
https://github.com/firecracker-microvm/firecracker/blob/main/docs/getting-started.md

## Prepare the guest rootfs

The rootfs must contain PostgreSQL (the tested configuration is PostgreSQL 17),
with the service enabled at boot and an initially empty benchmark database.
The adapter expects these defaults unless overridden in `.env.firecracker`:

- database: `bench`;
- role: `postgres`;
- password: `bench`;
- TCP port: `5432`.

PostgreSQL must listen on the guest network interface. In `postgresql.conf`, set:

```conf
listen_addresses = '*'
```

In `pg_hba.conf`, allow the private network selected by
`FIRECRACKER_NETWORK_CIDR`, for example:

```conf
host all all 172.16.0.0/16 scram-sha-256
```

The adapter creates one TAP interface and one `/30` network for each microVM.
The guest IP is encoded in the NIC MAC address, following the Firecracker
getting-started convention (`06:00:AC:10:00:02` maps to `172.16.0.2`). If the custom
rootfs does not already configure `eth0` from this MAC address, mount the image and
install the helper and systemd unit:

```bash
sudo mkdir -p /mnt/fc-rootfs
sudo mount -o loop "$FIRECRACKER_ROOTFS" /mnt/fc-rootfs
sudo install -D -m 0755 scripts/firecracker/guest-network.sh \
  /mnt/fc-rootfs/usr/local/sbin/envbench-guest-network
sudo install -D -m 0644 scripts/firecracker/envbench-guest-network.service \
  /mnt/fc-rootfs/etc/systemd/system/envbench-guest-network.service
sudo mkdir -p /mnt/fc-rootfs/etc/systemd/system/multi-user.target.wants
sudo ln -sfn ../envbench-guest-network.service \
  /mnt/fc-rootfs/etc/systemd/system/multi-user.target.wants/envbench-guest-network.service
sudo umount /mnt/fc-rootfs
```

The helper configures `eth0` before PostgreSQL starts. The guest rootfs must also
contain `ip` from `iproute2`. If the rootfs already has an equivalent MAC-derived
static network setup, the helper is not needed.

## Configure the host adapter

Copy `.env.firecracker.example` to `.env.firecracker` and adjust the paths and
network range. Export its variables before running EnvBench:

```bash
set -a
. ./.env.firecracker
set +a
```

`FIRECRACKER_NETWORK_CIDR` is divided into `/30` links. For each VM, the adapter
assigns the first usable address to its TAP interface and encodes the second usable
address in the guest MAC. Use a private range that does not overlap with the host's
LAN, VPN or Docker networks. The default `/16` provides many independent links.

The adapter clones the base rootfs to a per-VM directory using
`cp --reflink=auto --sparse=always`. If the filesystem supports reflinks, the clone
may share unchanged extents; otherwise `cp` falls back to copying the file. The rootfs
clone is part of environment creation and therefore contributes to `time-to-ready`.
The SQL dump restore is measured separately as `state_load_time_ms`.

## Run scenarios

```bash
go run ./cmd/envbench scenarios/s1_firecracker.yaml
go run ./cmd/envbench scenarios/s2_firecracker.yaml
go run ./cmd/envbench scenarios/s3_firecracker.yaml
go run ./cmd/envbench scenarios/s4_firecracker.yaml
go run ./cmd/envbench scenarios/s5_firecracker.yaml
go run ./cmd/envbench scenarios/s6_firecracker.yaml
```

S1 uses an empty database. S2, S3, S5 and S6 restore
`scenarios/sql/test_dump.sql`. S4 uses the same prepared dump and changes only the
first test environment. S5 creates logical dumps with `pg_dump` between migration
steps, so the existing scenario runner can create the next VM from the new state.

## Lifecycle and limitations

- `CreateEnv` clones the rootfs, creates a TAP device, writes the Firecracker VM
  configuration and starts the microVM with `--config-file` and an API socket.
- The common engine waits for a successful client connection and `SELECT 1`, then
  restores a `dump` state if requested.
- `DeleteEnv` stops the Firecracker process, removes the TAP device and per-VM files.
- `Snapshot` exports the current database with `pg_dump` for S5.
- The adapter does not use Firecracker snapshots or guest-memory snapshots. It also
  does not measure host/guest CPU, RAM or block I/O yet.
- It starts Firecracker directly, without the `jailer`; use this adapter for a
  controlled benchmark host, not as a production boundary for untrusted workloads.
- The rootfs is cloned for every VM. Therefore this adapter compares own-kernel
  microVM isolation, not a specialized shared-storage DB-branching mechanism.
- The guest image, PostgreSQL service, network helper and host TAP permissions must
  be prepared before the experiment. A real VM launch is required to validate the
  host and guest setup; a successful Go build alone does not establish that the
  guest PostgreSQL endpoint is reachable.
