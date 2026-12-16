"""Generate ESPHome inference traces and score the four-output multi-head gate."""

from __future__ import annotations

from collections import deque
from dataclasses import dataclass
from itertools import product
from pathlib import Path

from .artifacts import (
    integer, number, object_fields, read_artifact, sequence, sha256_file, sha256_value, text, write_artifact,
)
from .streaming import FEATURE_STEP_MS, HEADS, STRIDE, PcmStream

WINDOW = 4
_SPLITS = ("training", "validation", "testing")
_REQUIRED = ("id", "source_group", "audio_sha256", "kind")
_FIELDS = ("general", "child", "confusable", "candidate")


def _metadata(row, field, value_key):
    object_fields(row, field, (*_REQUIRED, value_key), ("persona", "phrase"))
    for key in ("id", "source_group"):
        text(row[key], f"{field}.{key}")
    sha256_value(row["audio_sha256"], f"{field}.audio_sha256")
    kind = row["kind"]
    labels = {"positive": {"persona"}, "confusable": {"phrase"}, "ambient": set()}
    if not isinstance(kind, str) or kind not in labels or labels[kind] != (row.keys() & {"persona", "phrase"}):
        raise ValueError(f"{field}: invalid clip kind or labels")
    for label in labels[kind]:
        text(row[label], f"{field}.{label}")
    return {key: row[key] for key in (*_REQUIRED, *labels[kind])}


def trace_stream(manifest: Path, model: Path) -> dict:
    """Replay split WAVs, emitting legacy scalar or ordered multi-head traces."""
    data, _ = read_artifact(manifest)
    object_fields(data, "replay", ("split", "clips"))
    if data["split"] not in _SPLITS:
        raise ValueError(f"expected a replay split in {_SPLITS}")
    digest = sha256_file(model)
    clips = []
    width = None
    for i, row in enumerate(sequence(data["clips"], "replay.clips")):
        field = f"replay.clips[{i}]"
        metadata = _metadata(row, field, "path")
        path = manifest.parent / text(row["path"], f"{field}.path")
        if sha256_file(path) != metadata["audio_sha256"]:
            raise ValueError(f"audio content changed: {path}")
        stream = PcmStream(model, heads=width)
        width = stream.width
        scores = stream.wav(path)
        if not len(scores):
            raise ValueError(f"{path}: no fresh inference outputs")
        clips.append({**metadata, "scores": (scores[:, 0] if width == 1 else scores).tolist()})
    traces = {"split": data["split"], "model_sha256": digest, "clips": clips}
    if width == len(HEADS):
        traces["heads"] = list(HEADS)
    return traces


@dataclass(frozen=True, slots=True)
class _Cutoffs:
    general: int
    child: int
    confusable: int
    candidate: int

    @classmethod
    def parse(cls, cutoffs):
        object_fields(cutoffs, "cutoffs", _FIELDS)
        values = [integer(cutoffs[key], f"{key} cutoff", 0, 255) for key in _FIELDS]
        if values[-1] >= min(values[:2]):
            raise ValueError("candidate cutoff must be lower than both wake cutoffs")
        return cls(*values)

    def as_dict(self):
        return {key: getattr(self, key) for key in _FIELDS}


@dataclass(frozen=True, slots=True)
class _Clip:
    metadata: dict
    outputs: int
    sums: list[tuple[int, int, int]]


def _rolling(rows, field):
    recent = deque()
    sums = []
    general = child = confusable = 0
    for row in rows:
        if not isinstance(row, list) or len(row) != len(HEADS) or any(type(v) is not int or not 0 <= v <= 255 for v in row):
            raise ValueError(f"{field}: expected [general,child,confusable] byte scores")
        if len(recent) == WINDOW:
            g, c, n = recent.popleft()
            general -= g
            child -= c
            confusable -= n
        recent.append(row)
        g, c, n = row
        general += g
        child += c
        confusable += n
        if len(recent) == WINDOW:
            sums.append((general, child, confusable))
    return sums


def _load(path, split=None, *, seal=None):
    row, digest = read_artifact(path, seal=seal)
    object_fields(row, "traces", ("split", "model_sha256", "heads", "clips"))
    if row["split"] not in _SPLITS or (split is not None and row["split"] != split):
        raise ValueError(f"{path}: expected the {split or 'training, validation or testing'} split")
    if row["heads"] != list(HEADS):
        raise ValueError(f"{path}: expected ordered heads {HEADS}")
    model = sha256_value(row["model_sha256"], "traces.model_sha256")
    ids, hashes, clips = set(), set(), []
    for i, item in enumerate(sequence(row["clips"], "traces.clips")):
        field = f"traces.clips[{i}]"
        metadata = _metadata(item, field, "scores")
        clip_id, digest_audio = metadata["id"], metadata["audio_sha256"]
        if clip_id in ids or digest_audio in hashes:
            raise ValueError(f"{field}: duplicate clip id or audio digest")
        ids.add(clip_id)
        hashes.add(digest_audio)
        rows = sequence(item["scores"], f"{field}.scores")
        clips.append(_Clip(metadata, len(rows), _rolling(rows, f"{field}.scores")))
    return row["split"], model, digest, clips


def _counts(sums, cutoffs):
    g_limit, c_limit, n_limit, candidate_limit = (getattr(cutoffs, key) * WINDOW for key in _FIELDS)
    general = child = candidate = 0
    full_latched = candidate_latched = False
    for g, c, n in sums:
        if max(g, c) <= candidate_limit:
            full_latched = candidate_latched = False
        elif not full_latched:
            if n <= n_limit and (g > g_limit or c > c_limit):
                if g > g_limit:
                    general += 1
                else:
                    child += 1
                full_latched = True
            elif not candidate_latched:
                candidate += 1
                candidate_latched = True
    return general, child, candidate


def _metrics(clips, cutoffs):
    personas, phrases = {}, {}
    ambient = {"seconds": 0.0, "general": 0, "child": 0, "candidate": 0, "trials": 0}
    for clip in clips:
        row = clip.metadata
        g, c, candidate = _counts(clip.sums, cutoffs)
        if row["kind"] == "ambient":
            ambient["seconds"] += clip.outputs * (FEATURE_STEP_MS * STRIDE / 1000)
            result = ambient
        else:
            target, name = (personas, row["persona"]) if row["kind"] == "positive" else (phrases, row["phrase"])
            result = target.setdefault(name, {"general": 0, "child": 0, "candidate": 0, "trials": 0, "hits": 0, "candidate_hits": 0})
            result["hits"] += bool(g or c)
            result["candidate_hits"] += bool(candidate)
        result["general"] += g
        result["child"] += c
        result["candidate"] += candidate
        result["trials"] += 1
    for result in personas.values():
        result["recall"] = result["hits"] / result["trials"]
    seconds = ambient["seconds"]
    ambient["false_accepts_per_hour"] = (ambient["general"] + ambient["child"]) * 3600 / seconds if seconds else None
    ambient["candidates_per_hour"] = ambient["candidate"] * 3600 / seconds if seconds else None
    n_negative = sum(row["trials"] for row in phrases.values())
    n_false = sum(row["hits"] for row in phrases.values())
    return {"personas": personas, "ambient": ambient, "confusable": {
        "phrases": phrases, "trials": n_negative, "false_accepts": n_false,
        "false_accept_rate": n_false / n_negative if n_negative else None,
    }}


def score_stream(path, cutoffs):
    """Score fixed cutoffs without treating training diagnostics as validation."""
    thresholds = _Cutoffs.parse(cutoffs)
    split, model, digest, clips = _load(path)
    return {"split": split, "model_sha256": model, "traces_sha256": digest,
            "cutoffs": thresholds.as_dict(), "window": WINDOW, "metrics": _metrics(clips, thresholds)}


def _select(clips, grid, limits):
    object_fields(grid, "cutoff grid", _FIELDS)
    object_fields(limits, "calibration limits", ("ambient_fa_per_hour", "confusable_fa_rate"))
    ambient_limit = number(limits["ambient_fa_per_hour"], "ambient false accepts per hour", 0)
    confusable_limit = number(limits["confusable_fa_rate"], "confusable false accept rate", 0, 1)
    sweep = [sorted(set(integer(v, f"{key} cutoff", 0, 255) for v in sequence(grid[key], f"{key} grid"))) for key in _FIELDS]
    if len(sweep[1]) > 1 and not any(clip.metadata.get("persona") == "child" for clip in clips):
        raise ValueError("child cutoff calibration requires child validation positives; provide a fixed cutoff instead")
    if len(sweep[-1]) != 1:
        raise ValueError("candidate cutoff must be fixed; collection is not wake calibration")
    best = None
    for cutoffs in product(*sweep):
        current = _Cutoffs.parse(dict(zip(_FIELDS, cutoffs, strict=True)))
        metrics = _metrics(clips, current)
        ambient = metrics["ambient"]["false_accepts_per_hour"]
        confusable = metrics["confusable"]["false_accept_rate"]
        personas = metrics["personas"]
        if not personas or ambient is None or confusable is None:
            raise ValueError("calibration needs positive, confusable, and ambient validation clips")
        if ambient <= ambient_limit and confusable <= confusable_limit:
            recall = [row["recall"] for row in personas.values()]
            key = (min(recall), sum(recall), -ambient, -confusable, *cutoffs[:2], -cutoffs[2])
            if best is None or key > best[0]:
                best = (key, current.as_dict(), metrics)
    if best is None:
        raise ValueError("no thresholds satisfy the validation false-accept limits")
    return best[1], best[2]


def calibrate_v8(validation, testing_seal, grid, limits):
    """Freeze cutoffs using only validation traces and a detached testing digest."""
    testing_seal = sha256_value(testing_seal, "testing SHA-256")
    _, model, digest, clips = _load(validation, "validation")
    cutoffs, metrics = _select(clips, grid, limits)
    return {"model_sha256": model, "validation_sha256": digest, "testing_sha256": testing_seal,
            "grid": grid, "limits": limits, "window": WINDOW, "cutoffs": cutoffs, "metrics": metrics}


def evaluate_v8(validation, calibration, testing):
    """Verify the frozen decision before reading and scoring the sealed testing split."""
    decision, calibration_sha = read_artifact(calibration)
    object_fields(decision, "calibration", ("model_sha256", "validation_sha256", "testing_sha256", "grid", "limits", "window", "cutoffs", "metrics"))
    _, model, digest, validation_clips = _load(validation, "validation", seal=decision["validation_sha256"])
    cutoffs, metrics = _select(validation_clips, decision["grid"], decision["limits"])
    if model != decision["model_sha256"] or cutoffs != decision["cutoffs"] or metrics != decision["metrics"] or decision["window"] != WINDOW:
        raise ValueError("calibration does not match the validation decision")
    _, test_model, test_digest, testing_clips = _load(testing, "testing", seal=sha256_value(decision["testing_sha256"], "testing SHA-256"))
    if model != test_model:
        raise ValueError("validation and testing models differ")
    for key in ("id", "source_group", "audio_sha256"):
        seen = {clip.metadata[key] for clip in validation_clips}
        if any(clip.metadata[key] in seen for clip in testing_clips):
            raise ValueError(f"validation and testing contain a shared {key}")
    return {"model_sha256": model, "calibration_sha256": calibration_sha, "testing_sha256": test_digest,
            "window": WINDOW, "cutoffs": cutoffs, "metrics": _metrics(testing_clips, _Cutoffs.parse(cutoffs))}


def add_stream_commands(commands):
    def command(name, description, handler, *paths):
        parser = commands.add_parser(name, help=description)
        for field in paths:
            parser.add_argument(field, type=Path)
        parser.add_argument("--output", type=Path, required=True)
        parser.set_defaults(action=handler)
        return parser

    command("trace-stream", "replay local PCM WAVs through a scalar or three-head model", _trace_action, "manifest", "model")
    fixed = command("score-v8", "score fixed thresholds of three-head traces", _score_action, "traces")
    for field, default in zip(_FIELDS, (220, 220, 180, 115), strict=True):
        fixed.add_argument(f"--{field}", type=int, default=default)
    calibrate = command("calibrate-v8", "freeze thresholds using only validation traces", _calibrate_action, "validation", "settings")
    calibrate.add_argument("--testing-sha256", required=True)
    command("evaluate-v8", "score frozen thresholds on sealed, disjoint test traces", _evaluate_action, "validation", "calibration", "testing")


def _trace_action(args):
    write_artifact(args.output, trace_stream(args.manifest, args.model))
    return 0


def _score_action(args):
    write_artifact(args.output, score_stream(args.traces, {key: getattr(args, key) for key in _FIELDS}))
    return 0


def _calibrate_action(args):
    settings, _ = read_artifact(args.settings)
    object_fields(settings, "settings", ("grid", "limits"))
    write_artifact(args.output, calibrate_v8(args.validation, args.testing_sha256, settings["grid"], settings["limits"]))
    return 0


def _evaluate_action(args):
    write_artifact(args.output, evaluate_v8(args.validation, args.calibration, args.testing))
    return 0
