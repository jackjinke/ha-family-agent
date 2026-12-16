"""Persist an interaction and its optional command WAV using the collector layout."""

from hashlib import sha256
from io import BytesIO
import json
import wave

from .collector import CollectorStats
from .const import CHANNELS, SAMPLE_RATE, SAMPLE_WIDTH, WAV_HEADER_BYTES
from .storage import StorageBackend, StorageError


def command_wav(pcm: bytes | bytearray) -> bytes | None:
    """Wrap complete 16 kHz mono PCM16 frames in a WAV file."""
    if not pcm or len(pcm) % (CHANNELS * SAMPLE_WIDTH):
        return None
    output = BytesIO()
    with wave.open(output, "wb") as sound:
        sound.setparams((CHANNELS, SAMPLE_WIDTH, SAMPLE_RATE, 0, "NONE", "not compressed"))
        sound.writeframes(pcm)
    return output.getvalue()


async def async_write_interaction(
    backend: StorageBackend, stats: CollectorStats, prefix: str, record: dict, audio: bytes | None,
) -> None:
    """Publish the sidecar only after its command WAV, and count completed exports."""
    command = None
    try:
        if audio is not None:
            wav_path = f"{prefix}_command.wav"
            frames = (len(audio) - WAV_HEADER_BYTES) // (CHANNELS * SAMPLE_WIDTH)
            command = {
                "wav_file": wav_path.rsplit("/", 1)[-1],
                "sample_rate": SAMPLE_RATE,
                "channels": CHANNELS,
                "bits_per_sample": SAMPLE_WIDTH * 8,
                "num_frames": frames,
                "duration_ms": round(frames * 1000 / SAMPLE_RATE),
                "wav_bytes": len(audio),
                "wav_sha256": sha256(audio).hexdigest(),
            }
            await backend.async_write_file(wav_path, audio, "audio/wav")
        record["command_audio"] = command
        await backend.async_write_file(
            f"{prefix}_interaction.json", (json.dumps(record) + "\n").encode(), "application/json"
        )
    except StorageError as err:
        stats.storage_failed(err)
    else:
        stats.interactions += 1
        stats.command_recordings += int(command is not None)
        stats.notify()
