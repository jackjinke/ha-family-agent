"""HTTP/SSE transport for the Go hub."""

from collections.abc import AsyncIterator, Iterable, Iterator
from contextlib import asynccontextmanager
import json
from typing import Any

from aiohttp import ClientError, ClientResponse, ClientSession, ClientTimeout, StreamReader

from .const import DEFAULT_HUB_URL, DEFAULT_PACE, DEFAULT_REQUEST_TIMEOUT

SSEEvent = tuple[str, dict[str, Any]]

# The hub sends a heartbeat every 15 seconds when no turns are ready.
_DIRECT_IDLE_SECONDS = 35


class HubError(Exception):
    """The hub request or response did not complete successfully."""


class HubClientError(HubError):
    """The HTTP request or hub response failed."""


class HubAuthError(HubClientError):
    """The hub rejected the configured credentials."""


class _SSEParser:
    def __init__(self) -> None:
        self._event = ""
        self._data: list[str] = []
        self._first_line = True

    def feed(self, line: str | bytes) -> SSEEvent | None:
        if isinstance(line, bytes):
            try:
                line = line.decode("utf-8")
            except UnicodeDecodeError as err:
                raise HubError("Invalid UTF-8 in hub event stream") from err
        if self._first_line:
            line = line.removeprefix("\ufeff")
            self._first_line = False

        line = line.rstrip("\r\n")
        if not line:
            event, self._event = self._event, ""
            if not self._data:
                return None
            payload = "\n".join(self._data)
            self._data.clear()
            try:
                data = json.loads(payload)
            except ValueError as err:
                raise HubError("Invalid JSON in hub event stream") from err
            if not isinstance(data, dict):
                raise HubError("Hub event data must be a JSON object")
            return event or "message", data

        field, _, value = line.partition(":")
        value = value.removeprefix(" ")
        if field == "event":
            self._event = value
        elif field == "data":
            self._data.append(value)
        return None


def iter_sse_events(lines: Iterable[str | bytes]) -> Iterator[SSEEvent]:
    """Parse blank-line-delimited SSE frames without Home Assistant or a network."""
    parser = _SSEParser()
    for line in lines:
        if (event := parser.feed(line)) is not None:
            yield event


async def _json_object(response: ClientResponse) -> dict[str, Any]:
    try:
        data = await response.json()
    except ValueError as err:
        raise HubClientError("Invalid JSON in hub response") from err
    if not isinstance(data, dict):
        raise HubClientError("Hub response must be a JSON object")
    return data

async def _json_list(response: ClientResponse) -> list[dict[str, Any]]:
    try:
        data = await response.json(content_type=None)
    except (ClientError, ValueError) as err:
        raise HubError("Hub returned invalid JSON") from err
    if not isinstance(data, list):
        raise HubError("Hub returned a non-list JSON body")
    return [item for item in data if isinstance(item, dict)]



class HubClient:
    """Use Home Assistant's shared HTTP session without owning its lifetime."""

    def __init__(
        self,
        session: ClientSession,
        hub_url: str = DEFAULT_HUB_URL,
        api_token: str = "",
        request_timeout: float = DEFAULT_REQUEST_TIMEOUT,
    ) -> None:
        self._session = session
        self._hub_url = hub_url.rstrip("/")
        self._headers = {"Authorization": f"Bearer {api_token}"} if api_token else {}
        self._timeout = ClientTimeout(total=request_timeout)

    @asynccontextmanager
    async def _request(
        self, method: str, path: str, **kwargs: Any
    ) -> AsyncIterator[ClientResponse]:
        headers = self._headers | kwargs.pop("headers", {})
        timeout = kwargs.pop("timeout", self._timeout)
        try:
            async with self._session.request(
                method,
                self._hub_url + path,
                headers=headers,
                timeout=timeout,
                allow_redirects=False,
                raise_for_status=False,
                **kwargs,
            ) as response:
                if response.status in (401, 403):
                    raise HubAuthError(f"{method} {path} returned HTTP {response.status}")
                if not 200 <= response.status < 300:
                    raise HubClientError(f"{method} {path} returned HTTP {response.status}")
                yield response
        except (ClientError, TimeoutError) as err:
            raise HubClientError(f"{method} {path} failed: {type(err).__name__}") from err

    async def health(self) -> dict[str, Any]:
        """Fetch the hub status and its view of Assist configuration."""
        async with self._request("GET", "/api/v1/health") as response:
            health = await _json_object(response)
        if health.get("status") != "ok":
            raise HubClientError("Hub health endpoint did not report status 'ok'")
        return health

    async def verify_auth(self) -> None:
        """Validate the bearer token against a protected read-only endpoint."""
        async with self._request("GET", "/api/v1/nodes"):
            return


    async def stream_turn(self, payload: dict[str, Any]) -> AsyncIterator[SSEEvent]:
        """Dispatch a turn and yield hub events as they arrive."""
        async with self._request(
            "POST", "/api/v1/turn/stream", json=payload, headers={"Accept": "text/event-stream"}
        ) as response:
            if response.content_type != "text/event-stream":
                raise HubError("Hub turn response is not an event stream")
            parser = _SSEParser()
            async for line in response.content:
                if (event := parser.feed(line)) is not None:
                    yield event

    @asynccontextmanager
    async def direct_collector_stream(self) -> AsyncIterator[StreamReader]:
        """Open one authenticated subscription, with an idle rather than total timeout."""
        async with self._request(
            "GET", "/api/v1/collector/direct",
            headers={"Accept": "application/octet-stream"},
            timeout=ClientTimeout(connect=self._timeout.total, sock_read=_DIRECT_IDLE_SECONDS),
            auto_decompress=False,
        ) as response:
            if (
                response.status != 200
                or response.content_type != "application/octet-stream"
                or response.headers.get("Content-Encoding", "identity").lower() != "identity"
            ):
                raise HubClientError("Invalid direct collector stream response")
            yield response.content

    async def transcribe(self, pcm_bytes: bytes, language: str) -> str:
        """Pass 16 kHz mono PCM16 or WAV through to the hub."""
        async with self._request(
            "POST",
            "/api/v1/stt",
            params={"language": language},
            data=pcm_bytes,
            headers={"Content-Type": "application/octet-stream"},
        ) as response:
            data = await _json_object(response)
        if not isinstance(text := data.get("text"), str):
            raise HubError("Hub STT response is missing transcription text")
        return text

    async def synthesize(self, text: str, pace: str = DEFAULT_PACE) -> tuple[bytes, bool]:
        """Return WAV audio and whether it was served from the hub placeholder cache."""
        async with self._request(
            "POST", "/api/v1/tts", json={"text": text, "pace": pace}
        ) as response:
            if response.content_type != "audio/wav":
                raise HubError("Hub TTS response is not WAV audio")
            return await response.read(), response.headers.get("X-Placeholder-Cache") == "hit"

    async def list_mcp_servers(self, refresh: bool = False) -> list[dict[str, Any]]:
        """List configured MCP tool servers and their discovered tools on the hub."""
        params = {"refresh": "1"} if refresh else None
        async with self._request("GET", "/api/v1/mcp/servers", params=params) as response:
            data = await _json_object(response)
        servers = data.get("servers")
        if not isinstance(servers, list):
            raise HubError("Hub MCP servers response is missing servers list")
        return [item for item in servers if isinstance(item, dict)]

    async def upsert_mcp_server(
        self, name: str, url: str, bearer_token: str = "", optional: bool = True
    ) -> dict[str, Any]:
        """Add or update an external HTTP MCP tool server on the hub."""
        payload: dict[str, Any] = {
            "name": name.strip(),
            "transport": "http",
            "url": url.strip(),
            "optional": optional,
        }
        if bearer_token.strip():
            payload["bearer_token"] = bearer_token.strip()
        async with self._request("POST", "/api/v1/mcp/servers", json=payload) as response:
            data = await _json_object(response)
        server = data.get("server")
        if not isinstance(server, dict):
            raise HubError("Hub MCP upsert response is missing server object")
        return server

    async def delete_mcp_server(self, name: str) -> None:
        """Delete a dynamically configured MCP tool server from the hub."""
        from urllib.parse import quote

        async with self._request("DELETE", f"/api/v1/mcp/servers/{quote(name.strip(), safe='')}"):
            return

    async def list_members(self) -> list[dict[str, Any]]:
        """Return enrolled household member profiles from the hub."""
        async with self._request("GET", "/api/v1/members") as response:
            return await _json_list(response)

    async def list_voiceprints(self) -> list[dict[str, Any]]:
        """Return enrolled voiceprint metadata records from the hub."""
        async with self._request("GET", "/api/v1/voiceprints") as response:
            return await _json_list(response)

    async def list_memories(
        self, scope: str = "household", owner_id: str = "household", include_private: bool = False
    ) -> list[dict[str, Any]]:
        """Return active memory entries for the given scope and owner."""
        params = {
            "scope": scope,
            "owner_id": owner_id,
            "include_private": "true" if include_private else "false",
        }
        async with self._request("GET", "/api/v1/memories", params=params) as response:
            return await _json_list(response)

    async def list_schedules(self) -> list[dict[str, Any]]:
        """Return scheduled reminders and tasks from the hub."""
        async with self._request("GET", "/api/v1/schedules") as response:
            return await _json_list(response)

    async def list_nodes(self) -> list[dict[str, Any]]:
        """Return configured voice satellite nodes from the hub."""
        async with self._request("GET", "/api/v1/nodes") as response:
            return await _json_list(response)

    async def enroll_voiceprint(
        self, member_id: str, wav_bytes: bytes, source_artifact: str = "ha-dashboard"
    ) -> dict[str, Any]:
        """Enroll a WAV/PCM16k voiceprint sample for a specific member."""
        from urllib.parse import quote

        async with self._request(
            "POST",
            f"/api/v1/members/{quote(member_id.strip(), safe='')}/voiceprints",
            data=wav_bytes,
            headers={
                "Content-Type": "audio/wav",
                "X-Source-Artifact": source_artifact,
            },
        ) as response:
            return await _json_object(response)
