"""Proxy Assist speech synthesis to the hub."""

from collections.abc import AsyncIterable, AsyncIterator
from struct import Struct

from .const import DEFAULT_PACE, NAME, SPEECH_LANGUAGES
from .hub_client import HubClient, HubError

_FORMAT = Struct("<HHIIHH").pack(1, 1, 16000, 32000, 2, 16)
_CHUNK = Struct("<4sI")
_UNKNOWN_SIZE = 0xFFFFFFFF
_STREAM_HEADER = (
    _CHUNK.pack(b"RIFF", _UNKNOWN_SIZE) + b"WAVE"
    + _CHUNK.pack(b"fmt ", len(_FORMAT)) + _FORMAT
    + _CHUNK.pack(b"data", _UNKNOWN_SIZE)
)


def _wav_frames(wav: bytes) -> bytes:
    """Extract PCM frames without interpreting or resampling the audio."""
    if len(wav) < 12 or wav[:4] != b"RIFF" or wav[8:12] != b"WAVE":
        raise HubError("Hub TTS returned an invalid WAV header")
    _, size = _CHUNK.unpack_from(wav)
    end = size + 8
    if end > len(wav):
        raise HubError("Hub TTS returned a truncated WAV file")
    pcm_format = False
    offset = 12
    while offset + _CHUNK.size <= end:
        kind, size = _CHUNK.unpack_from(wav, offset)
        start = offset + _CHUNK.size
        stop = start + size
        if stop > end:
            break
        if kind == b"fmt ":
            pcm_format = size >= len(_FORMAT) and wav[start:start + len(_FORMAT)] == _FORMAT
        elif kind == b"data":
            if not pcm_format or size % 2:
                raise HubError("Hub TTS streaming needs 16 kHz mono PCM16 WAV audio")
            return wav[start:stop]
        offset = stop + (size % 2)
    raise HubError("Hub TTS WAV is missing a complete audio data chunk")


async def async_synthesize_text(hub_client: HubClient, text: str, pace: str = DEFAULT_PACE) -> bytes:
    """Return the hub's original WAV, including exact cached placeholder hits."""
    wav, _ = await hub_client.synthesize(text, pace)
    return wav


async def async_stream_wav(
    hub_client: HubClient, messages: AsyncIterable[str], pace: str = DEFAULT_PACE
) -> AsyncIterator[bytes]:
    """Synthesize complete clauses as they arrive under one streaming WAV header."""
    pending: list[str] = []
    streaming = False
    async for message in messages:
        clauses = message.split("\n")
        for clause in clauses[:-1]:
            pending.append(clause)
            text = "".join(pending).strip()
            pending.clear()
            if not text:
                continue
            wav = await async_synthesize_text(hub_client, text, pace)
            frames = _wav_frames(wav)
            if not streaming:
                # FFmpeg reads unknown-size WAV streams to EOF; each clause supplies just PCM.
                yield _STREAM_HEADER
                streaming = True
            yield frames
        pending.append(clauses[-1])

    if text := "".join(pending).strip():
        wav = await async_synthesize_text(hub_client, text, pace)
        yield _wav_frames(wav) if streaming else wav


try:
    from homeassistant.components.tts import TextToSpeechEntity, TTSAudioResponse
    from homeassistant.exceptions import HomeAssistantError
except ImportError:
    # The WAV proxies above are usable without HA Core.
    pass
else:

    class FamilyAgentTextToSpeechEntity(TextToSpeechEntity):
        """Expose the hub's cached and generated speech to Assist."""

        _attr_name = NAME
        _attr_default_language = SPEECH_LANGUAGES[0]
        _attr_supported_languages = list(SPEECH_LANGUAGES)
        _attr_supported_options = ["pace"]
        _attr_default_options = {"pace": DEFAULT_PACE}

        def __init__(self, entry_id: str, hub_client: HubClient) -> None:
            self._attr_unique_id = entry_id
            self._hub_client = hub_client

        async def async_get_tts_audio(self, message, language, options):
            try:
                wav = await async_synthesize_text(self._hub_client, message, options.get("pace", DEFAULT_PACE))
            except HubError as err:
                raise HomeAssistantError(str(err)) from err
            return "wav", wav

        async def async_stream_tts_audio(self, request):
            async def audio():
                try:
                    async for chunk in async_stream_wav(
                        self._hub_client, request.message_gen, request.options.get("pace", DEFAULT_PACE)
                    ):
                        yield chunk
                except HubError as err:
                    raise HomeAssistantError(str(err)) from err

            return TTSAudioResponse("wav", audio())

    async def async_setup_entry(hass, entry, async_add_entities) -> None:
        """Register the hub-backed TTS entity."""
        async_add_entities([FamilyAgentTextToSpeechEntity(entry.entry_id, entry.runtime_data)])
