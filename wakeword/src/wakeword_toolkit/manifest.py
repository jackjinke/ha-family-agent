"""Publish an evaluated ESPHome microWakeWord v2 model with a SHA-256 ledger."""

from __future__ import annotations

import shutil
from pathlib import Path
from tempfile import TemporaryDirectory

from .artifacts import integer, number, object_fields, read_artifact, sha256_file, write_artifact
from .calibration import Calibration, gate
from .recipe import Recipe


def _check_gate(data, field: str, comparison: str, threshold: float, maximum=float("inf")) -> None:
    data = object_fields(data, field, ("actual", "comparison", "threshold", "passed"))
    actual = number(data["actual"], f"{field}.actual", 0, maximum)
    expected = gate(actual, comparison, threshold)
    if data != expected or data["passed"] is not True:
        raise ValueError(f"evaluation does not pass {field}")


def _verify_evaluation(recipe: Recipe, calibration: Calibration, path: Path) -> str:
    report, digest = read_artifact(path)
    identity = {
        "split": "testing", "q": calibration.q, "w": calibration.w, "recipe_sha256": recipe.sha256,
        "model_sha256": calibration.model_sha256, "validation_sha256": calibration.validation_sha256,
        "testing_sha256": calibration.testing_sha256, "calibration_sha256": calibration.sha256,
    }
    object_fields(report, "evaluation", (*identity, "schema_version", "metrics", "gates", "passed"))
    integer(report["schema_version"], "evaluation.schema_version", 1, 1)
    if any(type(report[key]) is not type(value) or report[key] != value for key, value in identity.items()):
        raise ValueError("evaluation does not match the sealed calibration")
    if report["passed"] is not True:
        raise ValueError("export requires a passing held-out evaluation")
    criteria = recipe.acceptance
    gates = object_fields(report["gates"], "evaluation.gates", ("persona_recall", "ambient_fa_per_hour", "confusable_fa_rate"))
    personas = object_fields(gates["persona_recall"], "evaluation.gates.persona_recall", recipe.personas)
    for persona, result in personas.items():
        _check_gate(result, f"persona recall ({persona})", ">=", criteria.min_persona_recall, 1)
    _check_gate(gates["ambient_fa_per_hour"], "ambient FA/hour", "<=", criteria.max_ambient_fa_per_hour)
    _check_gate(gates["confusable_fa_rate"], "confusable FA rate", "<=", criteria.max_confusable_fa_rate, 1)
    return digest


def export_manifest(recipe: Recipe, calibration: Calibration, evaluation: Path, model: Path, destination: Path) -> dict:
    """Write a new deployment directory; hash the copied model and the exact manifest bytes."""
    evaluation_sha256 = _verify_evaluation(recipe, calibration, evaluation)
    if destination.exists() or destination.is_symlink():
        raise FileExistsError(f"export directory already exists: {destination}")
    hardware = recipe.hardware
    manifest = {
        "type": "micro", "version": 2, "wake_word": recipe.phrase, "trained_languages": [recipe.language],
        "author": recipe.author,
        "model": "model.tflite", "micro": {
            "probability_cutoff": calibration.q / 255,
            "feature_step_size": hardware.feature_step_size_ms,
            "sliding_window_size": calibration.w,
            "tensor_arena_size": hardware.tensor_arena_size,
            "minimum_esphome_version": hardware.minimum_esphome_version,
        },
    }
    destination.parent.mkdir(parents=True, exist_ok=True)
    with TemporaryDirectory(dir=destination.parent) as temp:
        staging = Path(temp)
        model_copy = staging / manifest["model"]
        shutil.copyfile(model, model_copy)
        model_sha256 = sha256_file(model_copy)
        if model_sha256 != calibration.model_sha256:
            raise ValueError("model bytes do not match the calibrated and evaluated model")
        manifest_path = staging / "manifest.json"
        write_artifact(manifest_path, manifest)
        ledger = {"schema_version": 1, "sha256": {
            "recipe": recipe.sha256, "model": model_sha256, "validation": calibration.validation_sha256,
            "testing": calibration.testing_sha256, "calibration": calibration.sha256,
            "evaluation": evaluation_sha256, "manifest": sha256_file(manifest_path),
        }}
        write_artifact(staging / "provenance.json", ledger)
        staging.rename(destination)
    return ledger
