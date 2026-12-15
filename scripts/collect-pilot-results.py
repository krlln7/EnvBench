#!/usr/bin/env python3
"""Flatten all S1-S6 adapter JSON results into per-repeat CSV and Markdown."""

from __future__ import annotations

import csv
import json
import re
import sys
from pathlib import Path
from typing import Any

FIELDS = (
    "scenario",
    "adapter",
    "command",
    "adapter_version",
    "repetitions",
    "repeat_index",
    "time_to_ready_ms",
    "time_to_ready_ms_by_n",
    "time_to_ready_ms_per_copy",
    "time_to_ready_ms_by_env",
    "time_to_ready_ms_by_step",
    "time_to_ready_ms_by_cycle",
    "preparation_cost_ms_by_step",
    "scenario_verdict",
    "execution_error",
    "process_error",
    "state_verdict",
    "reference_source",
    "reference_id",
    "step_reference_sources",
    "step_reference_ids",
    "L1_schema",
    "L1_schema_diffs",
    "L2_data",
    "L2_data_diffs",
    "L3_service",
    "L3_service_diffs",
    "initial_time_to_ready_ms_by_env",
    "initial_state_load_time_ms_by_env",
    "restart_time_ms",
    "restart_reference_verdict",
    "restore_time_ms",
    "restore_reference_verdict",
    "reuse_description",
    "last_over_first_ttr_ratio",
    "state_load_time_ms_by_cycle",
    "ratio_interpretation",
    "process_exit_code",
)


def read_json(path: Path) -> dict[str, Any] | None:
    try:
        value = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError):
        return None
    return value if isinstance(value, dict) else None


def read_text(path: Path, default: str = "") -> str:
    try:
        return path.read_text(encoding="utf-8").strip()
    except OSError:
        return default


def as_text(value: Any) -> str:
    if value is None:
        return ""
    if isinstance(value, (dict, list)):
        return json.dumps(value, ensure_ascii=False, sort_keys=True)
    return str(value)


def result_runs(data: dict[str, Any]) -> list[dict[str, Any]]:
    runs = data.get("runs")
    if isinstance(runs, list):
        return [run for run in runs if isinstance(run, dict)]
    if "metrics" in data or "checks" in data:
        return [data]
    return []


def make_rows(run_dir: Path, source_version: str) -> list[dict[str, str]]:
    rows: list[dict[str, str]] = []
    raw_dir = run_dir / "raw"

    for result_path in sorted(raw_dir.glob("s[1-6]_[a-z]*.json")):
        match = re.fullmatch(r"(s[1-6])_(docker|firecracker|neon)", result_path.stem)
        if not match:
            continue
        scenario, adapter = match.groups()
        command = read_text(run_dir / f"{scenario}_{adapter}.command.txt")
        exit_code = read_text(raw_dir / f"{scenario}_{adapter}.exit-code")
        data = read_json(result_path)
        runs = result_runs(data) if data is not None else []
        result_version = as_text(data.get("adapter_version")) if data else ""
        repetitions = str(len(runs)) if runs else ""

        if runs:
            for run in runs:
                metrics = run.get("metrics")
                checks = run.get("checks")
                if not isinstance(metrics, dict):
                    metrics = {}
                if not isinstance(checks, dict):
                    checks = {}
                level_statuses = {
                    level: {key: value for key, value in checks.items() if key.endswith("_" + level)}
                    for level in ("L1", "L2", "L3")
                }
                ttr_value: Any = metrics.get("time_to_ready_ms")
                if ttr_value is None:
                    for key in (
                        "time_to_ready_ms_by_n",
                        "time_to_ready_ms_by_env",
                        "time_to_ready_ms_by_step",
                        "time_to_ready_ms_by_cycle",
                    ):
                        if metrics.get(key) is not None:
                            ttr_value = {key: metrics[key]}
                            break

                rows.append(
                    {
                        "scenario": scenario,
                        "adapter": adapter,
                        "command": command,
                        "adapter_version": as_text(run.get("adapter_version")) or result_version or source_version,
                        "repetitions": repetitions,
                        "repeat_index": as_text(run.get("repeat_index")),
                        "time_to_ready_ms": as_text(ttr_value),
                        "time_to_ready_ms_by_n": as_text(metrics.get("time_to_ready_ms_by_n")),
                        "time_to_ready_ms_per_copy": as_text(metrics.get("time_to_ready_ms_per_copy")),
                        "time_to_ready_ms_by_env": as_text(metrics.get("time_to_ready_ms_by_env")),
                        "time_to_ready_ms_by_step": as_text(metrics.get("time_to_ready_ms_by_step")),
                        "time_to_ready_ms_by_cycle": as_text(metrics.get("time_to_ready_ms_by_cycle")),
                        "preparation_cost_ms_by_step": as_text(metrics.get("preparation_cost_ms_by_step")),
                        "scenario_verdict": as_text(run.get("verdict")),
                        "execution_error": as_text(run.get("execution_error")) or (as_text(data.get("execution_error")) if data else ""),
                        "process_error": read_text(run_dir / "logs" / f"{scenario}_{adapter}.log")[-4000:] if exit_code not in ("", "0") else "",
                        "state_verdict": as_text({
                            key: value for key, value in checks.items()
                            if value in ("equivalent", "not_equivalent")
                        }),
                        "reference_source": as_text(checks.get("reference_source")),
                        "reference_id": as_text(checks.get("reference_id")),
                        "step_reference_sources": as_text({
                            key: value for key, value in checks.items() if key.endswith("_reference_source")
                        }),
                        "step_reference_ids": as_text({
                            key: value for key, value in checks.items() if key.endswith("_reference_id")
                        }),
                        "L1_schema": as_text(level_statuses["L1"]),
                        "L1_schema_diffs": as_text({
                            key: value for key, value in checks.items() if key.endswith("_L1_diffs")
                        }),
                        "L2_data": as_text(level_statuses["L2"]),
                        "L2_data_diffs": as_text({
                            key: value for key, value in checks.items() if key.endswith("_L2_diffs")
                        }),
                        "L3_service": as_text(level_statuses["L3"]),
                        "L3_service_diffs": as_text({
                            key: value for key, value in checks.items() if key.endswith("_L3_diffs")
                        }),
                        "initial_time_to_ready_ms_by_env": as_text(metrics.get("initial_time_to_ready_ms_by_env")),
                        "initial_state_load_time_ms_by_env": as_text(metrics.get("initial_state_load_time_ms_by_env")),
                        "restart_time_ms": as_text(metrics.get("restart_time_ms")),
                        "restart_reference_verdict": as_text(metrics.get("restart_reference_verdict")),
                        "restore_time_ms": as_text(metrics.get("restore_time_ms")),
                        "restore_reference_verdict": as_text(metrics.get("restore_reference_verdict")),
                        "reuse_description": as_text(metrics.get("reuse_description")),
                        "last_over_first_ttr_ratio": as_text(metrics.get("last_over_first_ttr_ratio")),
                        "state_load_time_ms_by_cycle": as_text(metrics.get("state_load_time_ms_by_cycle")),
                        "ratio_interpretation": as_text(metrics.get("ratio_interpretation")),
                        "process_exit_code": exit_code,
                    }
                )
        else:
            rows.append(
                {
                    "scenario": scenario,
                    "adapter": adapter,
                    "command": command,
                    "adapter_version": result_version or source_version,
                    "repetitions": "",
                    "repeat_index": "",
                    "time_to_ready_ms": "",
                    "time_to_ready_ms_by_n": "",
                    "time_to_ready_ms_per_copy": "",
                    "time_to_ready_ms_by_env": "",
                    "time_to_ready_ms_by_step": "",
                    "time_to_ready_ms_by_cycle": "",
                    "preparation_cost_ms_by_step": "",
                    "scenario_verdict": as_text(data.get("verdict")) if data else "",
                    "execution_error": as_text(data.get("execution_error")) if data else "",
                    "process_error": read_text(run_dir / "logs" / f"{scenario}_{adapter}.log")[-4000:] if exit_code not in ("", "0") else "",
                    "state_verdict": "",
                    "reference_source": "",
                    "reference_id": "",
                    "step_reference_sources": "",
                    "step_reference_ids": "",
                    "L1_schema": "",
                    "L1_schema_diffs": "",
                    "L2_data": "",
                    "L2_data_diffs": "",
                    "L3_service": "",
                    "L3_service_diffs": "",
                    "initial_time_to_ready_ms_by_env": "",
                    "initial_state_load_time_ms_by_env": "",
                    "restart_time_ms": "",
                    "restart_reference_verdict": "",
                    "restore_time_ms": "",
                    "restore_reference_verdict": "",
                    "reuse_description": "",
                    "last_over_first_ttr_ratio": "",
                    "state_load_time_ms_by_cycle": "",
                    "ratio_interpretation": "",
                    "process_exit_code": exit_code,
                }
            )

    return rows


def write_csv(path: Path, rows: list[dict[str, str]]) -> None:
    with path.open("w", newline="", encoding="utf-8-sig") as handle:
        writer = csv.DictWriter(handle, fieldnames=FIELDS)
        writer.writeheader()
        writer.writerows(rows)


def markdown_cell(value: str) -> str:
    return value.replace("|", "\\|").replace("\n", " ")


def write_markdown(path: Path, rows: list[dict[str, str]]) -> None:
    with path.open("w", encoding="utf-8") as handle:
        handle.write("| " + " | ".join(FIELDS) + " |\n")
        handle.write("|" + "|".join("---" for _ in FIELDS) + "|\n")
        for row in rows:
            handle.write("| " + " | ".join(markdown_cell(row[field]) for field in FIELDS) + " |\n")


def main() -> int:
    if len(sys.argv) != 3:
        print(
            "usage: collect-pilot-results.py <run-directory> <adapter-version>",
            file=sys.stderr,
        )
        return 2

    run_dir = Path(sys.argv[1]).resolve()
    source_version = sys.argv[2]
    rows = make_rows(run_dir, source_version)
    write_csv(run_dir / "measurements.csv", rows)
    write_markdown(run_dir / "measurements.md", rows)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
