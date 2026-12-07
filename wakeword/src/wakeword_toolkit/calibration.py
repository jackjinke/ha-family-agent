"""Validation-only cutoff selection and fixed, byte-sealed held-out scoring."""

from __future__ import annotations

from collections import deque
from dataclasses import dataclass
from pathlib import Path
from typing import Iterable

from .artifacts import integer, object_fields, read_artifact, sequence, sha256_value, text
from .recipe import Recipe, phrase_key


@dataclass(frozen=True, slots=True)
class Trial:
    kind: str
    label: str | None

    @classmethod
    def from_row(cls, row: dict, recipe: Recipe, field: str) -> Trial:
        kind = row["kind"]
        if kind == "positive" and "persona" in row and "phrase" not in row:
            label = text(row["persona"], f"{field}.persona")
            if label in recipe.personas:
                return cls(kind, label)
        elif kind == "confusable" and "phrase" in row and "persona" not in row:
            key = phrase_key(text(row["phrase"], f"{field}.phrase"))
            for phrase in recipe.confusables:
                if key == phrase_key(phrase):
                    return cls(kind, phrase)
        elif kind == "ambient" and not ({"persona", "phrase"} & row.keys()):
            return cls(kind, None)
        raise ValueError(f"{field}: expected positive with a recipe persona, confusable with a recipe phrase, or unlabeled ambient")


@dataclass(frozen=True, slots=True)
class _Clip:
    id: str
    source_group: str
    audio_sha256: str
    trial: Trial
    scores: bytes
    peak: int


@dataclass(frozen=True, slots=True)
class _Traces:
    sha256: str
    model_sha256: str
    clips: list[_Clip]


@dataclass(frozen=True, slots=True)
class Calibration:
    sha256: str
    recipe_sha256: str
    model_sha256: str
    validation_sha256: str
    testing_sha256: str
    q: int
    w: int
    validation_metrics: dict


def _load_traces(path: Path, recipe: Recipe, split: str, *, seal: str | None = None) -> _Traces:
    row, digest = read_artifact(path, seal=seal)
    object_fields(row, "traces", ("split", "model_sha256", "clips"))
    if row["split"] != split:
        raise ValueError(f"{path}: expected the {split} split, got {row['split']!r}")
    model = sha256_value(row["model_sha256"], "traces.model_sha256")
    clip_ids, audio_hashes, clips = set(), set(), []
    for index, item in enumerate(sequence(row["clips"], "traces.clips")):
        field = f"traces.clips[{index}]"
        object_fields(item, field, ("id", "source_group", "audio_sha256", "kind", "scores"), ("persona", "phrase"))
        clip_id = text(item["id"], f"{field}.id")
        group = text(item["source_group"], f"{field}.source_group")
        digest_audio = sha256_value(item["audio_sha256"], f"{field}.audio_sha256")
        if clip_id in clip_ids or digest_audio in audio_hashes:
            raise ValueError(f"{field}: duplicate clip id or audio digest")
        clip_ids.add(clip_id)
        audio_hashes.add(digest_audio)
        scores = bytes(integer(score, f"{field}.scores entry", 0, 255) for score in sequence(item["scores"], f"{field}.scores"))
        clips.append(_Clip(clip_id, group, digest_audio, Trial.from_row(item, recipe, field), scores, max(scores)))
    return _Traces(digest, model, clips)


def _ensure_disjoint(validation: _Traces, testing: _Traces) -> None:
    for field in ("source_group", "audio_sha256", "id"):
        seen = {getattr(clip, field) for clip in validation.clips}
        if any(getattr(clip, field) in seen for clip in testing.clips):
            raise ValueError(f"validation and testing contain a shared {field}")


def _detections(clip: _Clip, q: int, w: int, stride: int) -> int:
    if clip.peak <= q:
        return 0
    limit = q * w
    samples = deque()
    total = latest = events = 0
    remaining = 100
    for score in clip.scores:
        # Firmware counts sub-cutoff frontend ticks, including ticks without a new inference.
        idle = stride - 1
        if latest < q and remaining:
            if remaining <= idle and total > limit:
                idle -= remaining
                events += 1
                total = 0
                samples.clear()
                remaining = 100
            remaining = max(0, remaining - idle)
        latest = score
        if len(samples) == w:
            total -= samples.popleft()
        total += score
        samples.append(score)
        if score < q and remaining:
            remaining -= 1
        if remaining == 0 and total > limit:
            events += 1
            total = latest = 0
            samples.clear()
            remaining = 100
    return events


def gate(actual: float | None, comparison: str, threshold: float) -> dict:
    passed = actual is not None and (actual >= threshold if comparison == ">=" else actual <= threshold)
    return {"actual": actual, "comparison": comparison, "threshold": threshold, "passed": passed}


def trial_metrics(recipe: Recipe, results: Iterable[tuple[Trial, int, float]]) -> dict:
    positives = {persona: {"trials": 0, "hits": 0} for persona in recipe.personas}
    confusables = {phrase: {"trials": 0, "hits": 0} for phrase in recipe.confusables}
    false_accepts = 0
    ambient_seconds = 0.0
    for trial, events, seconds in results:
        if trial.kind == "ambient":
            false_accepts += events
            ambient_seconds += seconds
        else:
            group = positives if trial.kind == "positive" else confusables
            row = group[trial.label]
            row["trials"] += 1
            row["hits"] += int(events > 0)
    for item in positives.values():
        item["recall"] = item["hits"] / item["trials"] if item["trials"] else None
    confusable_trials = sum(item["trials"] for item in confusables.values())
    confusable_hits = sum(item["hits"] for item in confusables.values())
    missing_phrases = any(item["trials"] == 0 for item in confusables.values())
    return {
        "personas": positives,
        "ambient": {
            "seconds": ambient_seconds, "false_accepts": false_accepts,
            "fa_per_hour": false_accepts * 3600 / ambient_seconds if ambient_seconds else None,
        },
        "confusables": {
            "per_phrase": confusables, "trials": confusable_trials, "false_accepts": confusable_hits,
            "fa_rate": None if missing_phrases else confusable_hits / confusable_trials,
        },
    }


def clip_gates(recipe: Recipe, metrics: dict) -> dict:
    return {
        "persona_recall": {key: gate(stats["recall"], ">=", recipe.acceptance.min_persona_recall)
                           for key, stats in metrics["personas"].items()},
        "confusable_fa_rate": gate(metrics["confusables"]["fa_rate"], "<=", recipe.acceptance.max_confusable_fa_rate),
    }


def _offline_gates(recipe: Recipe, metrics: dict) -> dict:
    return {**clip_gates(recipe, metrics), "ambient_fa_per_hour": gate(
        metrics["ambient"]["fa_per_hour"], "<=", recipe.acceptance.max_ambient_fa_per_hour
    )}


def gates_pass(gates: dict) -> bool:
    for entry in gates.values():
        passed = entry.get("passed")
        if not (passed if isinstance(passed, bool) else gates_pass(entry)):
            return False
    return True


def _results(recipe: Recipe, clips: Iterable[_Clip], q: int, w: int):
    stride = recipe.hardware.inference_stride
    seconds_per_score = recipe.hardware.feature_step_size_ms * stride / 1000
    for clip in clips:
        yield clip.trial, _detections(clip, q, w, stride), len(clip.scores) * seconds_per_score


def _select(recipe: Recipe, validation: _Traces) -> tuple[int, int, dict]:
    positives = [clip for clip in validation.clips if clip.trial.kind == "positive"]
    negatives = [clip for clip in validation.clips if clip.trial.kind != "positive"]
    if {clip.trial.label for clip in positives} != recipe.personas.keys():
        raise ValueError("validation split must include every recipe persona")
    bounds = recipe.calibration
    best = None
    for q in range(bounds.q_min, bounds.q_max + 1):
        for w in range(bounds.w_min, bounds.w_max + 1):
            negatives_metrics = trial_metrics(recipe, _results(recipe, negatives, q, w))
            ambient = negatives_metrics["ambient"]["fa_per_hour"]
            confusables = negatives_metrics["confusables"]["fa_rate"]
            if ambient is None or confusables is None:
                raise ValueError("validation split must include ambient and every recipe confusable")
            if ambient > recipe.acceptance.max_ambient_fa_per_hour or confusables > recipe.acceptance.max_confusable_fa_rate:
                continue
            positives_metrics = trial_metrics(recipe, _results(recipe, positives, q, w))["personas"]
            rank = (
                min(row["recall"] for row in positives_metrics.values()),
                sum(row["recall"] * recipe.personas[persona] for persona, row in positives_metrics.items()),
                -ambient, -confusables, -q, -w,
            )
            if best is None or rank > best[0]:
                best = rank, q, w, {**negatives_metrics, "personas": positives_metrics}
    if best is None:
        raise ValueError("no validation candidate meets both false-accept gates; revise the model before unsealing testing")
    return best[1:]


def calibrate(recipe: Recipe, validation_path: Path, testing_sha256: str) -> dict:
    """Choose q and w using validation traces and only the digest of sealed testing traces."""
    seal = sha256_value(testing_sha256, "testing seal")
    validation = _load_traces(validation_path, recipe, "validation")
    if validation.sha256 == seal:
        raise ValueError("validation bytes cannot be used as the testing seal")
    q, w, metrics = _select(recipe, validation)
    return {
        "schema_version": 1, "split": "validation", "recipe_sha256": recipe.sha256,
        "model_sha256": validation.model_sha256, "validation_sha256": validation.sha256,
        "testing_sha256": seal, "q": q, "w": w, "validation_metrics": metrics,
    }


def load_calibration(recipe: Recipe, path: Path) -> Calibration:
    data, digest = read_artifact(path)
    object_fields(data, "calibration", ("schema_version", "split", "recipe_sha256", "model_sha256",
                                         "validation_sha256", "testing_sha256", "q", "w", "validation_metrics"))
    integer(data["schema_version"], "calibration.schema_version", 1, 1)
    if data["split"] != "validation":
        raise ValueError("calibration must come from the validation split")
    if data["recipe_sha256"] != recipe.sha256:
        raise ValueError("calibration does not match this recipe")
    q = integer(data["q"], "calibration.q", recipe.calibration.q_min, recipe.calibration.q_max)
    w = integer(data["w"], "calibration.w", recipe.calibration.w_min, recipe.calibration.w_max)
    model = sha256_value(data["model_sha256"], "calibration.model_sha256")
    validation = sha256_value(data["validation_sha256"], "calibration.validation_sha256")
    testing = sha256_value(data["testing_sha256"], "calibration.testing_sha256")
    if testing == validation:
        raise ValueError("calibration has identical validation and testing digests")
    if not isinstance(data["validation_metrics"], dict):
        raise ValueError("calibration.validation_metrics must be an object")
    return Calibration(digest, recipe.sha256, model, validation, testing, q, w, data["validation_metrics"])


def evaluate(recipe: Recipe, validation_path: Path, calibration: Calibration, testing_path: Path) -> dict:
    """Verify the validation decision before opening and scoring the sealed testing bytes."""
    validation = _load_traces(validation_path, recipe, "validation")
    if validation.sha256 != calibration.validation_sha256 or validation.model_sha256 != calibration.model_sha256:
        raise ValueError("calibration does not match these validation traces")
    # Replaying the deterministic selection makes manual q/w changes detectable before unsealing.
    q, w, metrics = _select(recipe, validation)
    if (q, w, metrics) != (calibration.q, calibration.w, calibration.validation_metrics):
        raise ValueError("calibration does not match the validation-only selection")
    testing = _load_traces(testing_path, recipe, "testing", seal=calibration.testing_sha256)
    if testing.model_sha256 != calibration.model_sha256:
        raise ValueError("testing traces belong to a different model")
    _ensure_disjoint(validation, testing)
    metrics = trial_metrics(recipe, _results(recipe, testing.clips, q, w))
    gates = _offline_gates(recipe, metrics)
    return {
        "schema_version": 1, "split": "testing", "q": q, "w": w, "recipe_sha256": recipe.sha256,
        "model_sha256": testing.model_sha256, "validation_sha256": validation.sha256,
        "testing_sha256": testing.sha256, "calibration_sha256": calibration.sha256,
        "metrics": metrics, "gates": gates, "passed": gates_pass(gates),
    }