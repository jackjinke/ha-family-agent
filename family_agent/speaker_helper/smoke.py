#!/usr/bin/env python3
"""Exercise the real local helper with synthesized speech, without playing any audio."""

import array
import base64
import json
import math
from pathlib import Path
import subprocess
import sys
import tempfile
import wave


def request(out: Path, name: str, voice: str, text: str) -> bytes:
    source = out / f"{name}.wav"
    subprocess.run(["espeak-ng", "-v", voice, "-w", source, text], check=True)
    with wave.open(str(source), "rb") as wav:
        if wav.getnchannels() != 1 or wav.getsampwidth() != 2:
            raise ValueError("expected mono PCM16 from espeak-ng")
        frames = array.array("h", wav.readframes(wav.getnframes()))
        if sys.byteorder == "big":
            frames.byteswap()
        rate = wav.getframerate()
    samples = array.array("h")
    for i in range((len(frames) - 1) * 16000 // rate):
        start, delta = divmod(i * rate, 16000)
        samples.append((frames[start] * (16000 - delta) + frames[start + 1] * delta) // 16000)
    if sys.byteorder == "big":
        samples.byteswap()
    return json.dumps({"pcm16_b64": base64.b64encode(samples).decode(), "sample_rate": 16000}).encode()


def cosine(a: list[float], b: list[float]) -> float:
    return sum(x * y for x, y in zip(a, b, strict=True)) / (math.hypot(*a) * math.hypot(*b))


def main() -> None:
    if len(sys.argv) not in (4, 5):
        raise SystemExit(f"usage: {sys.argv[0]} BUNDLE_DIR MODEL.onnx SHA256 [alpine-container-image]")
    bundle, model = (Path(value).resolve(strict=True) for value in sys.argv[1:3])
    digest = sys.argv[3]
    if len(sys.argv) == 5:
        command = ["podman", "run", "--rm", "--network=none", "-i", "--security-opt=label=disable",
                   "-v", f"{bundle}:/speaker:ro", "-v", f"{model}:/model.onnx:ro", sys.argv[4],
                   "/speaker/embed", "/model.onnx"]
    else:
        command = [str(bundle / "embed"), str(model)]
    out = Path(tempfile.mkdtemp(prefix="voiceprint-synthetic-"))
    print(out, flush=True)
    utterances = [
        ("a1", "en-us+m2", "The train crossed the bridge before the morning light."),
        ("a2", "en-us+m2", "A silver engine pulled slowly along the steel tracks."),
        ("b1", "en-us+f3", "The train crossed the bridge before the morning light."),
    ]
    report = {"command": [*command, digest], "rerun_command": [sys.executable, *sys.argv], "utterances": utterances}
    vectors = []
    for name, voice, text in utterances:
        payload = request(out, name, voice, text)
        (out / f"{name}.json").write_bytes(payload)
        response = subprocess.run([*command, digest], input=payload, capture_output=True, check=True, timeout=25)
        data = json.loads(response.stdout)
        version = data["model_version"]
        vec = data["embedding"]
        if not version.startswith("sherpa-onnx-") or not version.endswith(f":sha256:{digest}"):
            raise ValueError(f"unexpected model version: {version}")
        if not 2 <= len(vec) <= 4096 or not 0 < math.hypot(*vec) < math.inf:
            raise ValueError("helper produced a zero, non-finite or invalid-sized embedding")
        vectors.append(vec)
    report.update(model_version=version, dimension=len(vec), same_synthetic_voice=cosine(vectors[0], vectors[1]),
                  different_synthetic_voice=cosine(vectors[0], vectors[2]))
    silence = json.dumps({"sample_rate": 16000, "pcm16_b64": base64.b64encode(bytes(32000)).decode()}).encode()
    different_digest = ("1" if digest[0] == "0" else "0") + digest[1:]
    for name, value, pcm, diagnostic in [
        ("silent_audio", digest, silence, "insufficient non-silent audio"),
        ("wrong_model_digest", different_digest, payload, "model SHA-256 mismatch"),
    ]:
        result = subprocess.run([*command, value], input=pcm, capture_output=True, timeout=25)
        if result.returncode == 0 or result.stdout or diagnostic not in result.stderr.decode():
            raise ValueError(f"helper did not reject {name}")
        report[f"reject_{name}"] = True
    (out / "results.json").write_text(json.dumps(report, indent=2) + "\n")
    print(json.dumps(report, indent=2))


if __name__ == "__main__":
    main()
