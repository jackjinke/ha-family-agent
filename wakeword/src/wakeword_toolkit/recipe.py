"""Validated wake-word recipes and their content identity."""

from __future__ import annotations

import math
import re
import unicodedata
from dataclasses import dataclass
from pathlib import Path
from types import MappingProxyType
from typing import Mapping

import yaml

from .artifacts import integer, number, object_fields, sequence, sha256_bytes, text

_REQUIRED_PERSONAS = {"adult_male", "adult_female", "senior", "child"}
_IDENTIFIER = re.compile(r"[a-z][a-z0-9_.-]*")


@dataclass(frozen=True, slots=True)
class HardwareProfile:
    profile: str
    mic_gain_db: float
    sample_rate_hz: int
    feature_step_size_ms: int
    inference_stride: int
    tensor_arena_size: int
    minimum_esphome_version: str


@dataclass(frozen=True, slots=True)
class CalibrationBounds:
    q_min: int
    q_max: int
    w_min: int
    w_max: int

    def includes(self, q: int, w: int) -> bool:
        return self.q_min <= q <= self.q_max and self.w_min <= w <= self.w_max


@dataclass(frozen=True, slots=True)
class Acceptance:
    min_persona_recall: float
    max_ambient_fa_per_hour: float
    max_confusable_fa_rate: float


@dataclass(frozen=True, slots=True)
class HilDriver:
    serial_port: str
    serial_baud: int
    node_id: str
    playback_host: str
    playback_device_id: str


@dataclass(frozen=True, slots=True)
class HilProfile:
    driver: HilDriver
    mic_cadence_ms: int
    max_gap_ms: int
    min_soak_seconds: int
    max_poisson_fa_per_hour: float


@dataclass(frozen=True, slots=True)
class Recipe:
    phrase: str
    language: str
    author: str
    positive_ratio: float
    negative_ratio: float
    personas: Mapping[str, float]
    confusables: tuple[str, ...]
    hardware: HardwareProfile
    calibration: CalibrationBounds
    acceptance: Acceptance
    hil: HilProfile
    sha256: str


class _RecipeLoader(yaml.SafeLoader):
    def compose_node(self, parent, index):
        if self.check_event(yaml.AliasEvent):
            raise ValueError("YAML aliases are not allowed in a recipe")
        return super().compose_node(parent, index)

    def construct_mapping(self, node, deep=False):
        if not isinstance(node, yaml.MappingNode):
            raise ValueError("expected a YAML mapping")
        mapping = {}
        for key_node, value_node in node.value:
            key = self.construct_object(key_node, deep=deep)
            if not isinstance(key, str):
                raise ValueError("recipe keys must be strings")
            if key in mapping:
                raise ValueError(f"duplicate key {key!r}")
            mapping[key] = self.construct_object(value_node, deep=deep)
        return mapping


def phrase_key(phrase: str) -> str:
    return " ".join(unicodedata.normalize("NFC", phrase).casefold().split())


def _matching_text(value, field, pattern):
    value = text(value, field)
    if not re.fullmatch(pattern, value):
        raise ValueError(f"{field} has an invalid format")
    return value


def _hardware(value) -> HardwareProfile:
    data = object_fields(value, "hardware", HardwareProfile.__dataclass_fields__)
    profile = _matching_text(data["profile"], "hardware.profile", _IDENTIFIER)
    gain = number(data["mic_gain_db"], "hardware.mic_gain_db", 0, 120)
    if profile.startswith("es7210_"):
        match = re.fullmatch(r"es7210_(\d+(?:\.\d+)?)db", profile)
        if not match or float(match[1]) != gain:
            raise ValueError("hardware.profile must give the same ES7210 gain as hardware.mic_gain_db")
    return HardwareProfile(
        profile, gain,
        integer(data["sample_rate_hz"], "hardware.sample_rate_hz", 16000, 16000),
        integer(data["feature_step_size_ms"], "hardware.feature_step_size_ms", 1, 30),
        integer(data["inference_stride"], "hardware.inference_stride", 1, 32),
        integer(data["tensor_arena_size"], "hardware.tensor_arena_size", 1, 2**31 - 1),
        _matching_text(data["minimum_esphome_version"], "hardware.minimum_esphome_version", r"\d+\.\d+\.\d+"),
    )


def _calibration(value) -> CalibrationBounds:
    data = object_fields(value, "calibration", CalibrationBounds.__dataclass_fields__)
    q_max = integer(data["q_max"], "calibration.q_max", 1, 254)
    w_max = integer(data["w_max"], "calibration.w_max", 1, 255)
    return CalibrationBounds(
        integer(data["q_min"], "calibration.q_min", 1, q_max), q_max,
        integer(data["w_min"], "calibration.w_min", 1, w_max), w_max,
    )


def _acceptance(value) -> Acceptance:
    data = object_fields(value, "acceptance", Acceptance.__dataclass_fields__)
    return Acceptance(
        number(data["min_persona_recall"], "acceptance.min_persona_recall", 0, 1, strictly_above=True),
        number(data["max_ambient_fa_per_hour"], "acceptance.max_ambient_fa_per_hour", 0),
        number(data["max_confusable_fa_rate"], "acceptance.max_confusable_fa_rate", 0, 1),
    )


def _hil(value) -> HilProfile:
    settings = set(HilProfile.__dataclass_fields__) - {"driver"}
    data = object_fields(value, "hil", settings | HilDriver.__dataclass_fields__.keys())
    cadence = integer(data["mic_cadence_ms"], "hil.mic_cadence_ms", 1, 60_000)
    return HilProfile(
        HilDriver(
            text(data["serial_port"], "hil.serial_port"),
            integer(data["serial_baud"], "hil.serial_baud", 1, 4_000_000),
            _matching_text(data["node_id"], "hil.node_id", _IDENTIFIER),
            _matching_text(data["playback_host"], "hil.playback_host", r"[A-Za-z0-9.:-]+"),
            text(data["playback_device_id"], "hil.playback_device_id"),
        ),
        cadence,
        integer(data["max_gap_ms"], "hil.max_gap_ms", cadence, 60_000),
        integer(data["min_soak_seconds"], "hil.min_soak_seconds", 1),
        number(data["max_poisson_fa_per_hour"], "hil.max_poisson_fa_per_hour", 0, strictly_above=True),
    )


def _parse(value, digest: str) -> Recipe:
    data = object_fields(value, "recipe", set(Recipe.__dataclass_fields__) - {"sha256"})
    phrase = text(data["phrase"], "phrase")
    language = _matching_text(data["language"], "language", r"[A-Za-z]{2,8}(?:-[A-Za-z0-9]{1,8})*")
    author = text(data["author"], "author")
    positive = number(data["positive_ratio"], "positive_ratio", 0, 1, strictly_above=True)
    negative = number(data["negative_ratio"], "negative_ratio", 0, 1, strictly_above=True)
    if not math.isclose(positive + negative, 1, rel_tol=0, abs_tol=1e-9) or max(positive, negative) == 1:
        raise ValueError("positive_ratio and negative_ratio must sum to 1, with neither equal to 1")

    personas = data["personas"]
    object_fields(personas, "personas", _REQUIRED_PERSONAS, personas.keys() if isinstance(personas, dict) else ())
    weights = {
        _matching_text(name, f"personas.{name}", _IDENTIFIER): number(
            weight, f"personas.{name}", 0, 1, strictly_above=True
        )
        for name, weight in personas.items()
    }
    if len(weights) != len(personas):
        raise ValueError("persona identifiers must be unique")
    if not math.isclose(sum(weights.values()), 1, rel_tol=0, abs_tol=1e-9):
        raise ValueError("persona weights must sum to 1")

    confusables = tuple(text(value, "confusables entry") for value in sequence(data["confusables"], "confusables"))
    keys = {phrase_key(confusable) for confusable in confusables}
    if phrase_key(phrase) in keys:
        raise ValueError("confusables cannot contain the target phrase")
    if len(keys) != len(confusables):
        raise ValueError("confusables must be unique")

    return Recipe(phrase, language, author, positive, negative, MappingProxyType(weights), confusables,
                  _hardware(data["hardware"]), _calibration(data["calibration"]),
                  _acceptance(data["acceptance"]), _hil(data["hil"]), digest)


def load_recipe(path: str | Path) -> Recipe:
    """Load a YAML recipe, rejecting unknown fields and invalid values."""
    path = Path(path)
    raw = path.read_bytes()
    try:
        return _parse(yaml.load(raw, Loader=_RecipeLoader), sha256_bytes(raw))
    except (ValueError, yaml.YAMLError, RecursionError) as error:
        raise ValueError(f"{path}: {error}") from error
