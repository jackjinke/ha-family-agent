"""Shared input checks and byte-exact artifact I/O."""

from __future__ import annotations

import hashlib
import json
import math
import re
from pathlib import Path
from tempfile import NamedTemporaryFile


def sha256_bytes(content: bytes) -> str:
    return hashlib.sha256(content).hexdigest()


def sha256_file(path: Path) -> str:
    with path.open("rb") as source:
        return hashlib.file_digest(source, "sha256").hexdigest()


def sha256_value(value, field: str) -> str:
    if not isinstance(value, str) or not re.fullmatch(r"[0-9a-f]{64}", value):
        raise ValueError(f"{field} must be a lowercase SHA-256 digest")
    return value


def object_fields(value, field: str, required, optional=()) -> dict:
    if not isinstance(value, dict) or not all(isinstance(key, str) for key in value):
        raise ValueError(f"{field} must be a mapping with string keys")
    missing = set(required).difference(value)
    unknown = value.keys() - set(required) - set(optional)
    if missing:
        raise ValueError(f"{field}: missing {', '.join(sorted(missing))}")
    if unknown:
        raise ValueError(f"{field}: unknown {', '.join(sorted(unknown))}")
    return value


def text(value, field: str) -> str:
    if not isinstance(value, str) or not value.strip() or not value.isprintable():
        raise ValueError(f"{field} must be nonempty printable text")
    return value.strip()


def integer(value, field: str, minimum: int, maximum: int | None = None) -> int:
    if type(value) is not int or value < minimum or (maximum is not None and value > maximum):
        limits = f"between {minimum} and {maximum}" if maximum is not None else f"at least {minimum}"
        raise ValueError(f"{field} must be an integer {limits}")
    return value


def number(value, field: str, minimum: float, maximum: float = math.inf, *, strictly_above=False) -> float:
    if type(value) not in (int, float):
        raise ValueError(f"{field} must be a number")
    try:
        value = float(value)
    except OverflowError:
        raise ValueError(f"{field} must be finite") from None
    if not math.isfinite(value) or not minimum <= value <= maximum or (strictly_above and value == minimum):
        lower = ">" if strictly_above else ">="
        upper = f" and <= {maximum:g}" if math.isfinite(maximum) else ""
        raise ValueError(f"{field} must be finite, {lower} {minimum:g}{upper}")
    return value


def sequence(value, field: str, *, allow_empty=False) -> list:
    if not isinstance(value, list) or (not allow_empty and not value):
        raise ValueError(f"{field} must be {'a' if allow_empty else 'a nonempty'} list")
    return value


def _unique_object(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError(f"duplicate key {key!r}")
        result[key] = value
    return result


def _invalid_constant(value):
    raise ValueError(f"invalid JSON constant {value}")


def read_artifact(path: Path, *, seal: str | None = None) -> tuple[dict, str]:
    raw = path.read_bytes()
    digest = sha256_bytes(raw)
    if seal is not None and digest != seal:
        raise ValueError(f"{path}: bytes do not match the testing seal")
    try:
        data = json.loads(raw, object_pairs_hook=_unique_object, parse_constant=_invalid_constant)
    except (UnicodeError, ValueError, RecursionError) as error:
        raise ValueError(f"{path}: invalid JSON: {error}") from error
    if not isinstance(data, dict):
        raise ValueError(f"{path}: expected a JSON object")
    return data, digest


def write_artifact(path: Path, value: dict) -> None:
    # A final exclusive link prevents overwriting evidence and never exposes a partial report.
    path.parent.mkdir(parents=True, exist_ok=True)
    with NamedTemporaryFile(mode="w", dir=path.parent, encoding="utf-8") as temporary:
        json.dump(value, temporary, ensure_ascii=False, indent=2, sort_keys=True, allow_nan=False)
        temporary.write("\n")
        temporary.flush()
        path.hardlink_to(temporary.name)
