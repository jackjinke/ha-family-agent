"""Build-time binding for a private, calibrated pronunciation bank."""

import hashlib
import json
import math
import struct
from pathlib import Path

TEMPLATE_BYTES = 16 * 20
RECORD_BYTES = TEMPLATE_BYTES + 4
MAX_TEMPLATES = 12


def load_bank(descriptor: Path, scalar_manifest: Path) -> bytes:
    """Resolve both local binaries relative to their manifests, not the build cwd."""
    binding = json.loads(descriptor.read_bytes())
    if not isinstance(binding, dict) or binding.get("format") != "frame-cosine-v1":
        raise ValueError("expected a frame-cosine-v1 pronunciation descriptor")
    manifest = json.loads(scalar_manifest.read_bytes())
    if manifest["micro"]["feature_step_size"] != 10:
        raise ValueError("personal wake requires a 10 ms microWakeWord frontend")
    with (scalar_manifest.parent / manifest["model"]).open("rb") as model:
        if hashlib.file_digest(model, "sha256").hexdigest() != binding.get("model_sha256"):
            raise ValueError("personal wake bank was calibrated for a different scalar model")
    with descriptor.with_suffix(".bin").open("rb") as bank:
        data = bank.read(MAX_TEMPLATES * RECORD_BYTES + 1)
    count, remainder = divmod(len(data), RECORD_BYTES)
    if remainder or not 1 <= count <= MAX_TEMPLATES:
        raise ValueError(f"expected 1–{MAX_TEMPLATES} complete personal wake templates and their cutoffs")
    if hashlib.sha256(data).hexdigest() != binding.get("bank_sha256"):
        raise ValueError("personal wake bank checksum mismatch")
    for cutoff in struct.unpack_from(f"<{count}f", data, count * TEMPLATE_BYTES):
        if not math.isfinite(cutoff) or not 0 < cutoff < 1:
            raise ValueError("personal wake cutoffs must be finite and strictly between zero and one")
    return data
