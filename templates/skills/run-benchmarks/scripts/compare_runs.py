#!/usr/bin/env python3
"""
compare_runs.py — компактный кроссплатформенный инструмент замера времени выполнения команд
для скилла run-benchmarks платформы Harness (чистая стандартная библиотека Python 3).

Поддерживает:
1) Замер одной команды с прогревом и сохранением результата в JSON (--cmd ... [--save-json ...]);
2) Сравнение текущего замера с ранее сохранённым Baseline JSON (--cmd ... --compare-json ...);
3) Чередующееся (interleaved A/B/A/B) сравнение двух команд (--baseline ... --candidate ...).
"""

import argparse
import json
import math
import statistics
import subprocess
import sys
import time
from typing import Any, Dict, List, Optional


def percentile(sorted_vals: List[float], pct: float) -> float:
    if not sorted_vals:
        return 0.0
    if len(sorted_vals) == 1:
        return sorted_vals[0]
    rank = (pct / 100.0) * (len(sorted_vals) - 1)
    low = int(math.floor(rank))
    high = int(math.ceil(rank))
    if low == high:
        return sorted_vals[low]
    weight = rank - low
    return sorted_vals[low] * (1.0 - weight) + sorted_vals[high] * weight


def summarize_samples(label: str, cmd: str, samples_ms: List[float]) -> Dict[str, Any]:
    ordered = sorted(samples_ms)
    med = statistics.median(ordered)
    mean = statistics.fmean(ordered)
    stdev = statistics.stdev(ordered) if len(ordered) >= 2 else 0.0
    q25 = percentile(ordered, 25.0)
    q75 = percentile(ordered, 75.0)
    iqr = q75 - q25
    p95 = percentile(ordered, 95.0)
    return {
        "label": label,
        "command": cmd,
        "runs": len(ordered),
        "median_ms": round(med, 3),
        "p95_ms": round(p95, 3),
        "min_ms": round(ordered[0], 3),
        "max_ms": round(ordered[-1], 3),
        "mean_ms": round(mean, 3),
        "stdev_ms": round(stdev, 3),
        "iqr_ms": round(iqr, 3),
        "samples_ms": [round(x, 3) for x in samples_ms],
    }


def run_once(cmd: str, cwd: Optional[str], timeout_sec: float) -> float:
    start = time.perf_counter()
    try:
        proc = subprocess.run(
            cmd,
            shell=True,
            cwd=cwd,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            timeout=timeout_sec,
        )
    except subprocess.TimeoutExpired as exc:
        raise RuntimeError(
            f"Команда превысила таймаут {timeout_sec}с: {cmd}"
        ) from exc

    elapsed_ms = (time.perf_counter() - start) * 1000.0
    if proc.returncode != 0:
        stderr_tail = proc.stderr.decode("utf-8", errors="replace").strip()[-400:]
        stdout_tail = proc.stdout.decode("utf-8", errors="replace").strip()[-400:]
        details = stderr_tail or stdout_tail or "(пустой вывод)"
        raise RuntimeError(
            f"Команда завершилась с кодом {proc.returncode}: {cmd}\nВывод: {details}"
        )
    return elapsed_ms


def measure_single(
    label: str, cmd: str, warmup: int, runs: int, cwd: Optional[str], timeout_sec: float
) -> Dict[str, Any]:
    for _ in range(warmup):
        run_once(cmd, cwd=cwd, timeout_sec=timeout_sec)
    samples = [run_once(cmd, cwd=cwd, timeout_sec=timeout_sec) for _ in range(runs)]
    return summarize_samples(label, cmd, samples)


def measure_interleaved(
    base_label: str,
    base_cmd: str,
    cand_label: str,
    cand_cmd: str,
    warmup: int,
    runs: int,
    cwd: Optional[str],
    timeout_sec: float,
) -> tuple[Dict[str, Any], Dict[str, Any]]:
    for _ in range(warmup):
        run_once(base_cmd, cwd=cwd, timeout_sec=timeout_sec)
        run_once(cand_cmd, cwd=cwd, timeout_sec=timeout_sec)

    base_samples: List[float] = []
    cand_samples: List[float] = []
    for idx in range(runs):
        # Чередуем порядок в чётных и нечётных парах (AB / BA), чтобы сгладить линейный тренд
        if idx % 2 == 0:
            base_samples.append(run_once(base_cmd, cwd=cwd, timeout_sec=timeout_sec))
            cand_samples.append(run_once(cand_cmd, cwd=cwd, timeout_sec=timeout_sec))
        else:
            cand_samples.append(run_once(cand_cmd, cwd=cwd, timeout_sec=timeout_sec))
            base_samples.append(run_once(base_cmd, cwd=cwd, timeout_sec=timeout_sec))

    return (
        summarize_samples(base_label, base_cmd, base_samples),
        summarize_samples(cand_label, cand_cmd, cand_samples),
    )


def build_comparison(base: Dict[str, Any], cand: Dict[str, Any]) -> Dict[str, Any]:
    b_med = base["median_ms"]
    c_med = cand["median_ms"]
    delta_ms = c_med - b_med
    delta_pct = ((c_med - b_med) / b_med * 100.0) if b_med > 0 else 0.0
    speedup = (b_med / c_med) if c_med > 0 else 0.0

    # Консервативная эвристика шума: разница меньше 2% или меньше половины суммы IQR
    noise_band_ms = 0.5 * (base.get("iqr_ms", 0.0) + cand.get("iqr_ms", 0.0))
    within_noise = abs(delta_pct) < 2.0 or (
        noise_band_ms > 0 and abs(delta_ms) < noise_band_ms
    )

    if within_noise:
        verdict = "WITHIN_NOISE (разница в пределах погрешности/разброса)"
    elif delta_ms < 0:
        verdict = f"FASTER ({speedup:.2f}x быстрее, {delta_pct:+.2f}% по медиане)"
    else:
        verdict = f"SLOWER ({delta_pct:+.2f}% медленнее по медиане)"

    return {
        "delta_median_ms": round(delta_ms, 3),
        "delta_median_pct": round(delta_pct, 2),
        "speedup_factor": round(speedup, 3),
        "within_noise_estimate": within_noise,
        "verdict": verdict,
    }


def format_markdown(
    cand: Dict[str, Any],
    base: Optional[Dict[str, Any]] = None,
    comp: Optional[Dict[str, Any]] = None,
) -> str:
    rows = [base, cand] if base is not None else [cand]
    lines = [
        "| Серия | Прогонов | Median (ms) | P95 (ms) | Min (ms) | Max (ms) | IQR (ms) | Stdev (ms) |",
        "| :--- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |",
    ]
    for r in rows:
        lines.append(
            f"| `{r['label']}` | {r['runs']} | **{r['median_ms']:.2f}** | {r['p95_ms']:.2f} | "
            f"{r['min_ms']:.2f} | {r['max_ms']:.2f} | {r['iqr_ms']:.2f} | {r['stdev_ms']:.2f} |"
        )
    if base is not None and comp is not None:
        lines.append("")
        lines.append(
            f"**Итог сравнения (`{base['label']}` -> `{cand['label']}`):** "
            f"`{comp['delta_median_ms']:+.2f} ms` (`{comp['delta_median_pct']:+.2f}%`, "
            f"`{comp['speedup_factor']:.2f}x`) — **{comp['verdict']}**"
        )
    return "\n".join(lines)


def parse_args() -> argparse.Namespace:
    p = argparse.ArgumentParser(
        description="Воспроизводимый замер и сравнение времени выполнения команд (Harness run-benchmarks)."
    )
    p.add_argument("--cmd", help="Команда для одиночного замера (или замера Candidate с --compare-json)")
    p.add_argument("--label", default="candidate", help="Метка для --cmd (по умолчанию: candidate)")
    p.add_argument("--baseline", help="Команда Baseline для чередующегося A/B сравнения")
    p.add_argument("--candidate", help="Команда Candidate для чередующегося A/B сравнения")
    p.add_argument("--warmup", type=int, default=2, help="Число прогревочных прогонов (по умолчанию: 2)")
    p.add_argument("--runs", type=int, default=9, help="Число зачётных прогонов (по умолчанию: 9)")
    p.add_argument("--timeout", type=float, default=120.0, help="Таймаут одного прогона в секундах")
    p.add_argument("--cwd", default=None, help="Рабочая директория для запуска команды")
    p.add_argument("--save-json", default=None, help="Путь для сохранения JSON-снимка замера")
    p.add_argument("--compare-json", default=None, help="Путь к ранее сохранённому JSON Baseline")
    p.add_argument(
        "--format",
        choices=["markdown", "json"],
        default="markdown",
        help="Формат вывода (markdown или json)",
    )
    return p.parse_args()


def main() -> int:
    args = parse_args()
    if args.warmup < 0 or args.runs < 1:
        print("Ошибка: требуется --warmup >= 0 и --runs >= 1.", file=sys.stderr)
        return 2

    has_ab = bool(args.baseline or args.candidate)
    if has_ab and (not args.baseline or not args.candidate or args.cmd):
        print(
            "Ошибка: используйте либо пару (--baseline и --candidate), либо одиночный --cmd.",
            file=sys.stderr,
        )
        return 2
    if not has_ab and not args.cmd:
        print(
            "Ошибка: укажите --cmd '...' или пару --baseline '...' --candidate '...'.",
            file=sys.stderr,
        )
        return 2

    try:
        base_summary: Optional[Dict[str, Any]] = None
        comp_summary: Optional[Dict[str, Any]] = None

        if has_ab:
            base_summary, cand_summary = measure_interleaved(
                base_label="baseline",
                base_cmd=args.baseline,
                cand_label="candidate",
                cand_cmd=args.candidate,
                warmup=args.warmup,
                runs=args.runs,
                cwd=args.cwd,
                timeout_sec=args.timeout,
            )
            comp_summary = build_comparison(base_summary, cand_summary)
        else:
            label = args.label
            if args.save_json and not args.compare_json and label == "candidate":
                label = "baseline"
            cand_summary = measure_single(
                label=label,
                cmd=args.cmd,
                warmup=args.warmup,
                runs=args.runs,
                cwd=args.cwd,
                timeout_sec=args.timeout,
            )
            if args.compare_json:
                with open(args.compare_json, "r", encoding="utf-8") as fh:
                    loaded = json.load(fh)
                base_summary = loaded.get("result", loaded)
                comp_summary = build_comparison(base_summary, cand_summary)

        payload: Dict[str, Any] = {"result": cand_summary}
        if base_summary is not None:
            payload["baseline"] = base_summary
        if comp_summary is not None:
            payload["comparison"] = comp_summary

        if args.save_json:
            with open(args.save_json, "w", encoding="utf-8", newline="\n") as fh:
                json.dump(payload, fh, ensure_ascii=False, indent=2)
                fh.write("\n")

        if args.format == "json":
            print(json.dumps(payload, ensure_ascii=False, indent=2))
        else:
            print(format_markdown(cand_summary, base=base_summary, comp=comp_summary))
        return 0
    except Exception as exc:
        print(f"Ошибка замера: {exc}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
