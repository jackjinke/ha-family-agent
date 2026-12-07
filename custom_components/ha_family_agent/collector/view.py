"""Home Assistant endpoint for upload-only satellite credentials."""

from aiohttp import web
from homeassistant.components.http import HomeAssistantView

from . import get_collector
from .const import UPLOAD_API_PATH


class WakeAudioUploadView(HomeAssistantView):
    """Accept WAV uploads authenticated by the enabled collector only."""

    url = UPLOAD_API_PATH
    name = "api:ha_family_agent:collector:upload"
    requires_auth = False

    def __init__(self, hass) -> None:
        self._hass = hass

    async def post(self, request: web.Request) -> web.Response:
        runtime = get_collector(self._hass)
        if runtime is None:
            raise web.HTTPNotFound
        return await runtime.uploads.handle_upload(request)
