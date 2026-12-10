#!/usr/bin/env python3
"""Create a human-readable pilot table and a per-repeat CSV from EnvBench JSON."""

from __future__ import annotations

import csv
import json
import statistics
import sys
from pathlib import Path
from typing import Any

ADAPTERS = ("docker", "firecracker", "neon")


def load_json(path: Path) -> dict[str, Any] | None:
    try:
        value = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError):
        return None
    return value if isinstance(value, dict) else None


def read_exit_code(path: Path) -> int | None:
    try:
        return int(path.read_text(encoding="utf-8").strip())
    except (OSError, ValueError):
        return None


def first_error(path: Path) -> str:
    try:
        lines = [line.strip() for line in path.read_text(encoding="utf-8", errors="replace").splitlines() if line.strip()]
    except OSError:
        return "no log available"
    return lines[-1] if lines else "no error details in log"


def fmt_ms(values: list[float]) -> str:
    if not values:
        return "—"
    median = statistics.median(values)
    return f"{median:.1f} ({min(values):.1f}–{max(values):.1f}) ms"


def run_rows(result: dict[str, Any]) -> list[dict[str, Any]]:
    runs = result.get("runs")
    if isinstance(runs, list) and runs:
        return [r for r in runs if isinstance(r, dict)]
    return [result]


def state_fields(run: dict[str, Any]) -> tuple[str, str, str, str, str]:
    checks = run.get("checks") or run.get("Checks") or {}
    if not isinstance(checks, dict):
        checks = {}
    verdict = str(run.get("verdict", "unknown"))
    l1 = str(checks.get("E1_L1", "missing"))
    l2 = str(checks.get("E1_L2", "missing"))
    l3 = str(checks.get("E1_L3", "missing"))
    reference_source = str(checks.get("reference_source", "unknown"))
    passed = verdict == "admitted" and checks.get("E1") == "equivalent" and l1 == l2 == l3 == "ok"
    state = "PASS" if passed else "FAIL"
    return state, l1, l2, l3, reference_source


def main() -> int:
    if len(sys.argv) != 2:
        print("usage: summarize-pilot.py <run-directory>", file=sys.stderr)
        return 2

    run_dir = Path(sys.argv[1]).resolve()
    info_path = run_dir / "run-info.txt"
    metadata: dict[str, str] = {}
    if info_path.exists():
        for line in info_path.read_text(encoding="utf-8").splitlines():
            if "=" in line:
                key, value = line.split("=", 1)
                metadata[key] = value
    planned = int(metadata.get("repeats_per_adapter", "0") or "0")

    csv_path = run_dir / "measurements.csv"
    csv_fields = [
        "adapter", "command", "adapter_version", "planned_repeats", "repeat_index",
        "time_to_ready_ms", "verdict", "state_validation", "L1_schema", "L2_data",
        "L3_service", "reference_source", "logical_state_id", "error",
    ]
    summary_rows: list[dict[str, str]] = []
    all_passed = True

    with csv_path.open("w", newline="", encoding="utf-8") as handle:
        writer = csv.DictWriter(handle, fieldnames=csv_fields)
        writer.writeheader()

        for adapter in ADAPTERS:
            command_path = run_dir / f"{adapter}.command.txt"
            command = command_path.read_text(encoding="utf-8").strip() if command_path.exists() else "—"
            output_path = run_dir / "raw" / f"{adapter}.json"
            log_path = run_dir / "logs" / f"{adapter}.log"
            exit_code = read_exit_code(run_dir / "raw" / f"{adapter}.exit-code")
            data = load_json(output_path)

            rows: list[dict[str, Any]] = []
            adapter_version = "unknown"
            times: list[float] = []
            passed_count = 0
            levels_ok = {"L1": 0, "L2": 0, "L3": 0}
            sources: set[str] = set()
            errors: list[str] = []

            if data is not None:
                adapter_version = str(data.get("adapter_version", "unknown"))
                rows = run_rows(data)
                for index, run in enumerate(rows, start=1):
                    metrics = run.get("metrics") or run.get("Metrics") or {}
                    if not isinstance(metrics, dict):
                        metrics = {}
                    raw_time = metrics.get("time_to_ready_ms")
                    try:
                        elapsed = float(raw_time)
                        times.append(elapsed)
                        time_text: str | float = elapsed
                    except (TypeError, ValueError):
                        time_text = ""
                    state, l1, l2, l3, reference_source = state_fields(run)
                    verdict = str(run.get("verdict", "unknown"))
                    if state == "PASS":
                        passed_count += 1
                    for level, value in (("L1", l1), ("L2", l2), ("L3", l3)):
                        if value == "ok":
                            levels_ok[level] += 1
                    sources.add(reference_source)
                    writer.writerow({
                        "adapter": adapter,
                        "command": command,
                        "adapter_version": str(run.get("adapter_version", adapter_version)),
                        "planned_repeats": planned,
                        "repeat_index": run.get("repeat_index", index),
                        "time_to_ready_ms": time_text,
                        "verdict": verdict,
                        "state_validation": state,
                        "L1_schema": l1,
                        "L2_data": l2,
                        "L3_service": l3,
                        "reference_source": reference_source,
                        "logical_state_id": run.get("logical_state_id", metadata.get("logical_state_id", "")),
                        "error": "",
                    })
            else:
                error = first_error(log_path)
                errors.append(error)
                writer.writerow({
                    "adapter": adapter,
                    "command": command,
                    "adapter_version": "unknown",
                    "planned_repeats": planned,
                    "repeat_index": "",
                    "time_to_ready_ms": "",
                    "verdict": "execution_failed" if exit_code not in (0, None) else "missing_result",
                    "state_validation": "NOT_RUN",
                    "L1_schema": "—",
                    "L2_data": "—",
                    "L3_service": "—",
                    "reference_source": "—",
                    "logical_state_id": metadata.get("logical_state_id", ""),
                    "error": error,
                })

            completed = len(rows)
            if data is None or exit_code != 0:
                overall = "ERROR"
            elif completed == planned and planned > 0 and passed_count == completed:
                overall = "PASS"
            elif completed > 0:
                overall = "FAIL"
            else:
                overall = "NOT RUN"

            if completed:
                validation = f"{overall}: {passed_count}/{completed}; L1 {levels_ok['L1']}/{completed}, L2 {levels_ok['L2']}/{completed}, L3 {levels_ok['L3']}/{completed}"
            else:
                validation = f"ERROR: {errors[0] if errors else first_error(log_path)}"

            if overall != "PASS":
                all_passed = False

            summary_rows.append({
                "adapter": adapter,
                "command": f"`{command}`" if command else "—",
                "version": adapter_version,
                "repeats": f"{completed}/{planned}",
                "time": fmt_ms(times),
                "validation": validation,
            })

    summary_path = run_dir / "summary.md"
    with summary_path.open("w", encoding="utf-8") as handle:
        handle.write("# EnvBench — pilot results\n\n")
        handle.write(f"- Run: `{metadata.get('run_id', run_dir.name)}`\n")
        handle.write(f"- Started: `{metadata.get('started_at', 'unknown')}`\n")
        handle.write(f"- Scenario: `{metadata.get('scenario', 's2')}`\n")
        handle.write(f"- Logical state: `{metadata.get('logical_state_id', 'unknown')}`\n")
        handle.write(f"- Dataset: `{metadata.get('dataset_file', 'unknown')}` (SHA-256 `{metadata.get('dataset_sha256', 'unknown')}`; rows in `_test`: {metadata.get('dataset_rows', 'unknown')})\n")
        handle.write(f"- Source revision: `{metadata.get('source_revision', 'unknown')}`\n")
        handle.write(f"- Docker image ID: `{metadata.get('docker_image_id', 'unknown')}`\n")
        handle.write(f"- Firecracker: `{metadata.get('firecracker_version', 'unknown')}`; kernel SHA-256 `{metadata.get('firecracker_kernel_sha256', 'unknown')}`; rootfs SHA-256 `{metadata.get('firecracker_rootfs_sha256', 'unknown')}`\n")
        handle.write(f"- Adapter source version: `{metadata.get('adapter_version_source', 'unknown')}`\n\n")
        handle.write("| Adapter | Command | Adapter version | Repeats | Time to ready, ms (median; min–max) | State validation |\n")
        handle.write("|---|---|---|---:|---:|---|\n")
        for row in summary_rows:
            handle.write(
                f"| {row['adapter']} | {row['command']} | `{row['version']}` | {row['repeats']} | {row['time']} | {row['validation']} |\n"
            )

        handle.write("\n## Measurement interpretation\n\n")
        handle.write("`time_to_ready_ms` is measured by EnvBench from the start of environment creation through successful PostgreSQL client readiness after state preparation. The correctness checker runs afterwards and is not included in this duration. Docker and Firecracker restore the SQL fixture; Neon creates a child branch from the prepared reference branch. The metric therefore compares end-to-end environment preparation paths, not an isolated storage operation.\n\n")
        handle.write("## Pilot limitations\n\n")
        handle.write("- Only one small dataset and one scenario (S2) are measured; three rows are not representative of large production databases.\n")
        handle.write("- Five repetitions (or the configured `PILOT_REPEATS`) are suitable for an initial check, not for statistically strong conclusions. Report distributions and avoid ranking by a single median.\n")
        handle.write("- Docker and Firecracker run locally, while Neon uses managed compute and a remote API/network path. CPU and memory allocations, host placement, and provider-side scheduling are not fully controllable or equivalent.\n")
        handle.write("- All scenario files say `mode: cold`, but the adapters document that the cold/warm label is not enforced. Treat this as a configuration label, not a verified cold-cache condition.\n")
        handle.write("- The result is conditional on the configured Firecracker rootfs/kernel, Docker `postgres:17` image, Neon project/region, and network conditions. These versions and hashes are recorded separately where available.\n")
        handle.write("- State validation is a correctness gate: L1 compares normalized schema, L2 compares table row counts and content fingerprints, and L3 compares sequences, extensions, selected PostgreSQL settings (including `server_version`), and table privileges. An L3 difference can reflect platform/version configuration rather than user-table content; inspect the reported level before interpreting it as a dataset mismatch.\n\n")
        handle.write("## Next-semester plan\n\n")
        handle.write("1. Expand the dataset matrix by database size and structure; retain a common logical state identifier and verify contents across every adapter.\n")
        handle.write("2. Add mass branching (S3), mutation/isolation/reset (S4), migration chains (S5), and repeated reuse (S6), while keeping correctness checks outside the timed interval.\n")
        handle.write("3. Measure multiple concurrency levels and environment counts; report median, percentiles, spread, failures, and resource consumption rather than a weighted aggregate score.\n")
        handle.write("4. Make cold/warm conditions operationally enforceable, record image/rootfs/Neon configuration and exact software versions, and repeat runs under controlled host load.\n")
        handle.write("5. Separate local provisioning cost, state acquisition/restore cost, network readiness, and managed-service activation where the adapters expose those boundaries.\n")
        handle.write("\nPer-repeat measurements are in [`measurements.csv`](measurements.csv); raw EnvBench JSON and logs are stored in `raw/` and `logs/`.\n")

    print(f"Pilot summary written: {summary_path}")
    print(f"Per-repeat measurements written: {csv_path}")
    return 0 if all_passed else 1


if __name__ == "__main__":
    raise SystemExit(main())
