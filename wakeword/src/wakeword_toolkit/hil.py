"""Score physical ESPHome benchmark and soak captures without a hardware dependency."""

from __future__ import annotations

import math
import re
from dataclasses import asdict, dataclass, field
from pathlib import Path

from .artifacts import integer, object_fields, read_artifact, sequence, sha256_value, text
from .calibration import Calibration, Trial, clip_gates, gate, gates_pass, trial_metrics
from .recipe import Recipe, phrase_key

_ANSI = re.compile(r"\x1b\[[0-?]*[ -/]*[@-~]")
_MARKER = re.compile(r"\b(HIL_MIC|HIL_WAKE)\b")
_FLOAT = r"-?\d{1,3}(?:\.\d{1,6})?"
_MIC = re.compile(
    rf"rms_db=({_FLOAT}) peak_db=({_FLOAT}) peak=(\d{{1,9}}) clipped=(\d{{1,9}}) "
    rf"n=(\d{{1,9}}) gain=({_FLOAT}) cutoff=(\d{{1,3}})"
)
_WAKE = re.compile(rf"phrase=(.+) gain=({_FLOAT}) cutoff=(\d{{1,3}})")
_MAX_TIME_MS = (1 << 53) - 1


def _poisson_mean_upper_95(count: int) -> float:
    if count == 0:
        return -math.log(0.05)
    log_factorial = math.lgamma(count + 1)
    log_tail = math.log(0.05)

    def log_cdf(mean):
        # The root is above count. Factoring out P(X=count) keeps the sum stable.
        term = total = 1.0
        for i in range(count, 0, -1):
            term *= i / mean
            if total + term == total:
                break
            total += term
        return count * math.log(mean) - mean - log_factorial + math.log(total)

    lower = float(count)
    upper = lower + math.sqrt(count + 1)
    while log_cdf(upper) > log_tail:
        upper = count + 2 * (upper - count)
    while True:
        mid = (lower + upper) / 2
        if mid == lower or mid == upper:
            return upper
        if log_cdf(mid) > log_tail:
            lower = mid
        else:
            upper = mid


@dataclass(slots=True)
class _Window:
    id: str
    trial: Trial
    start_ms: int
    end_ms: int
    audio_sha256: str
    playback_ok: bool
    mic_samples: dict[int, int] = field(default_factory=dict)
    last_mic_ms: int | None = None
    max_gap_ms: int = 0
    wakes: int = 0
    errors: list[dict] = field(default_factory=list)

    def _error(self, row: int, reason: str) -> None:
        self.errors.append({"serial_row": row, "reason": reason})

    def handle(self, stamp: int, line: str, row: int, recipe: Recipe, cutoff: int) -> None:
        line = _ANSI.sub("", line)
        marker = _MARKER.search(line)
        if marker is None:
            return
        kind = marker[1]
        payload = line[marker.end():].strip()
        matched = (_MIC if kind == "HIL_MIC" else _WAKE).fullmatch(payload)
        if matched is None:
            self._error(row, f"malformed {kind}")
            return
        fields = matched.groups()
        if int(fields[-1]) != cutoff or not math.isclose(
            float(fields[-2]), recipe.hardware.mic_gain_db, abs_tol=0.051, rel_tol=0
        ):
            self._error(row, f"{kind} cutoff or microphone gain differs from the calibrated recipe")
            return
        if kind == "HIL_WAKE":
            if phrase_key(fields[0]) != phrase_key(recipe.phrase):
                self._error(row, "unexpected detected phrase")
            else:
                self.wakes += 1
            return

        rms_db, peak_db, peak, clipped, samples, _, _ = fields
        peak, clipped, samples = int(peak), int(clipped), int(samples)
        cadence = recipe.hil.mic_cadence_ms
        nominal_samples = cadence * recipe.hardware.sample_rate_hz // 1000
        if not (-180 <= float(rms_db) <= float(peak_db) <= 0 and 0 <= peak <= 32768
                and 0 <= clipped <= samples <= 2 * nominal_samples):
            self._error(row, "invalid microphone measurements")
            return
        if 5 * samples < 4 * nominal_samples:
            return  # An underfilled interval does not establish microphone coverage.
        slot = (stamp - self.start_ms) // cadence
        self.mic_samples[slot] = max(samples, self.mic_samples.get(slot, 0))
        previous = self.start_ms if self.last_mic_ms is None else self.last_mic_ms
        self.max_gap_ms = max(self.max_gap_ms, stamp - previous)
        self.last_mic_ms = stamp

    def summarize(self, recipe: Recipe) -> tuple[dict, float | None]:
        cadence = recipe.hil.mic_cadence_ms
        duration = self.end_ms - self.start_ms
        expected = (duration + cadence - 1) // cadence
        observed = len(self.mic_samples)
        coverage = observed / expected
        last_gap = duration if self.last_mic_ms is None else self.end_ms - self.last_mic_ms
        max_gap = max(self.max_gap_ms, last_gap)
        gates = {
            "playback": {"passed": self.playback_ok},
            "telemetry_valid": {"passed": not self.errors},
            "microphone_coverage": gate(coverage, ">=", 0.8),
            "microphone_gap_ms": gate(max_gap, "<=", recipe.hil.max_gap_ms),
        }
        passed = gates_pass(gates)
        # Missing cadence slots cannot contribute exposure to a false-accept bound.
        rate = recipe.hardware.sample_rate_hz
        covered_samples = sum(
            min(samples, min(cadence, duration - slot * cadence) * rate // 1000)
            for slot, samples in self.mic_samples.items()
        )
        seconds = covered_samples / rate if passed else None
        return {
            "id": self.id, "kind": self.trial.kind, "label": self.trial.label,
            "start_ms": self.start_ms, "end_ms": self.end_ms, "audio_sha256": self.audio_sha256,
            "mic_slots": {"observed": observed, "expected": expected}, "wakes_observed": self.wakes,
            "valid_seconds": seconds, "telemetry_errors": self.errors, "gates": gates, "passed": passed,
        }, seconds


def _load_windows(rows, recipe: Recipe, end: int, mode: str) -> list[_Window]:
    windows = []
    previous_end = 0
    ids = set()
    for index, row in enumerate(sequence(rows, "capture.windows")):
        field_name = f"capture.windows[{index}]"
        object_fields(row, field_name, ("id", "kind", "start_ms", "end_ms", "audio_sha256", "playback_ok"), ("persona", "phrase"))
        trial = Trial.from_row(row, recipe, field_name)
        if mode == "soak" and trial.kind != "ambient":
            raise ValueError("soak capture may contain only ambient windows")
        start = integer(row["start_ms"], f"{field_name}.start_ms", previous_end, end - 1)
        stop = integer(row["end_ms"], f"{field_name}.end_ms", start + recipe.hil.mic_cadence_ms, end)
        if mode == "soak" and start != previous_end:
            raise ValueError("soak windows must continuously cover the capture")
        if type(row["playback_ok"]) is not bool:
            raise ValueError(f"{field_name}.playback_ok must be a boolean")
        window_id = text(row["id"], f"{field_name}.id")
        if window_id in ids:
            raise ValueError(f"{field_name}.id is duplicated")
        ids.add(window_id)
        windows.append(_Window(window_id, trial, start, stop,
                               sha256_value(row["audio_sha256"], f"{field_name}.audio_sha256"), row["playback_ok"]))
        previous_end = stop
    if mode == "soak" and previous_end != end:
        raise ValueError("soak windows must continuously cover the capture")
    return windows


def _apply_serial(rows, windows: list[_Window], recipe: Recipe, cutoff: int, end: int) -> None:
    previous = 0
    window_index = 0
    for row_index, row in enumerate(sequence(rows, "capture.serial", allow_empty=True)):
        field_name = f"capture.serial[{row_index}]"
        object_fields(row, field_name, ("t_ms", "line"))
        stamp = integer(row["t_ms"], f"{field_name}.t_ms", previous, end)
        previous = stamp
        line = row["line"]
        if not isinstance(line, str) or "\n" in line or "\r" in line:
            raise ValueError(f"{field_name}.line must be a single serial line")
        while window_index < len(windows) and stamp >= windows[window_index].end_ms:
            window_index += 1
        if window_index < len(windows) and stamp >= windows[window_index].start_ms:
            windows[window_index].handle(stamp, line, row_index, recipe, cutoff)


def score_hil(recipe: Recipe, calibration: Calibration, capture_path: Path) -> dict:
    """Score timestamped serial evidence from a physical playback run."""
    data, digest = read_artifact(capture_path)
    object_fields(data, "capture", ("mode", "model_sha256", "hardware_profile", "w", "driver",
                                    "capture_end_ms", "windows", "serial"))
    mode = data["mode"]
    if mode not in ("benchmark", "soak"):
        raise ValueError("capture.mode must be benchmark or soak")
    if data["model_sha256"] != calibration.model_sha256 or data["hardware_profile"] != recipe.hardware.profile:
        raise ValueError("capture model or hardware profile does not match calibration and recipe")
    if integer(data["w"], "capture.w", 1, 255) != calibration.w:
        raise ValueError("capture sliding window does not match the calibrated value")
    if data["driver"] != asdict(recipe.hil.driver):
        raise ValueError("capture hardware driver identity does not match the recipe")
    end = integer(data["capture_end_ms"], "capture.capture_end_ms", 1, _MAX_TIME_MS)
    windows = _load_windows(data["windows"], recipe, end, mode)
    _apply_serial(data["serial"], windows, recipe, calibration.q, end)
    evidence = []
    results = []
    for window in windows:
        summary, seconds = window.summarize(recipe)
        evidence.append(summary)
        if seconds is not None:
            results.append((window.trial, window.wakes, seconds))
    metrics = trial_metrics(recipe, results)
    ambient = metrics["ambient"]
    telemetry_passed = all(entry["passed"] for entry in evidence)
    if any(window.trial.kind == "ambient" and not entry["passed"] for window, entry in zip(windows, evidence, strict=True)):
        ambient.update(seconds=None, false_accepts=None, fa_per_hour=None)
    hours = ambient["seconds"] / 3600 if ambient["seconds"] else 0
    upper = _poisson_mean_upper_95(ambient["false_accepts"]) / hours if hours else None
    ambient["poisson_upper95_fa_per_hour"] = upper

    gates = {"all_windows_valid": {"passed": telemetry_passed}}
    if mode == "benchmark":
        gates.update(clip_gates(recipe, metrics))
    else:
        gates["soak_seconds"] = gate(ambient["seconds"], ">=", recipe.hil.min_soak_seconds)
        gates["poisson_upper95_fa_per_hour"] = gate(upper, "<=", recipe.hil.max_poisson_fa_per_hour)
    return {
        "schema_version": 1, "mode": mode, "capture_sha256": digest, "recipe_sha256": recipe.sha256,
        "calibration_sha256": calibration.sha256, "model_sha256": calibration.model_sha256,
        "q": calibration.q, "w": calibration.w, "hardware_profile": recipe.hardware.profile,
        "windows": evidence, "metrics": metrics, "gates": gates, "passed": gates_pass(gates),
    }
