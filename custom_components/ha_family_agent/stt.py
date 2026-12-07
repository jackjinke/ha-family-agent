"""Proxy HA Assist microphone audio to the hub."""

from collections.abc import AsyncIterable
import logging

from .const import NAME, SPEECH_LANGUAGES
from .hub_client import HubClient, HubError

_LOGGER = logging.getLogger(__name__)


async def async_transcribe_stream(
    hub_client: HubClient, stream: AsyncIterable[bytes], language: str
) -> str:
    """Submit HA's WAV stream as one audio body to the hub."""
    audio = b"".join([chunk async for chunk in stream])
    return await hub_client.transcribe(audio, language)


try:
    from homeassistant.components.stt import (
        AudioBitRates,
        AudioChannels,
        AudioCodecs,
        AudioFormats,
        AudioSampleRates,
        SpeechResult,
        SpeechResultState,
        SpeechToTextEntity,
    )
except ImportError:
    # The audio proxy above is usable without HA Core.
    pass
else:

    class FamilyAgentSpeechToTextEntity(SpeechToTextEntity):
        """Expose the hub's speech recognition to Assist."""

        _attr_name = NAME
        supported_languages = list(SPEECH_LANGUAGES)
        supported_formats = [AudioFormats.WAV]
        supported_codecs = [AudioCodecs.PCM]
        supported_bit_rates = [AudioBitRates.BITRATE_16]
        supported_sample_rates = [AudioSampleRates.SAMPLERATE_16000]
        supported_channels = [AudioChannels.CHANNEL_MONO]

        def __init__(self, entry_id: str, hub_client: HubClient) -> None:
            self._attr_unique_id = entry_id
            self._hub_client = hub_client

        async def async_process_audio_stream(self, metadata, stream):
            try:
                text = await async_transcribe_stream(self._hub_client, stream, metadata.language)
            except HubError as err:
                _LOGGER.warning("Speech recognition bridge failed: %s", err)
                return SpeechResult(None, SpeechResultState.ERROR)
            return SpeechResult(text, SpeechResultState.SUCCESS)

    async def async_setup_entry(hass, entry, async_add_entities) -> None:
        """Register the hub-backed STT entity."""
        async_add_entities([FamilyAgentSpeechToTextEntity(entry.entry_id, entry.runtime_data)])
