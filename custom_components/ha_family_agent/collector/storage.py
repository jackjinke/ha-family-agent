"""The collector's local, WebDAV, and optional SMB storage adapters."""

from __future__ import annotations

from abc import ABC, abstractmethod
import asyncio
from base64 import b64encode
from collections.abc import Callable
from contextlib import ExitStack, suppress
import os
from pathlib import Path
from threading import Lock
from typing import Any
from urllib.parse import quote
from uuid import uuid4

from aiohttp import ClientError, ClientSession, ClientTimeout
from yarl import URL

from .const import (
    CONF_BACKEND,
    CONF_ENCRYPT,
    CONF_HOST,
    CONF_PASSWORD,
    CONF_PATH,
    CONF_PORT,
    CONF_SHARE,
    CONF_URL,
    CONF_USERNAME,
    DEFAULT_LOCAL_PATH,
    DEFAULT_SMB_PORT,
)

_LOCAL_DIR_FLAGS = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
_LOCAL_FILE_FLAGS = os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW


class StorageError(Exception):
    """A storage configuration or operation failed without exposing credentials."""


class MissingSmbDependency(StorageError):
    """The optional smbprotocol package is not installed in HA Core."""


def _path_parts(path: str) -> list[str]:
    parts = path.split("/")
    if "\\" in path or ":" in path or "\0" in path or any(part in ("", ".", "..") for part in parts):
        raise StorageError("Unsafe relative storage path")
    return parts


class StorageBackend(ABC):
    """Store an artifact under a relative path, or raise StorageError."""

    @abstractmethod
    async def async_test_connection(self) -> None:
        """Verify write access before saving a backend configuration."""

    @abstractmethod
    async def async_write_file(self, rel_path: str, data: bytes, content_type: str) -> None:
        """Write one artifact."""


class LocalStorageBackend(StorageBackend):
    """Store artifacts on the HA Core filesystem."""

    def __init__(self, base_path: str) -> None:
        self._root = Path(base_path)
        if not self._root.is_absolute() or "\0" in base_path:
            raise StorageError("Local storage needs an absolute path")

    async def async_test_connection(self) -> None:
        def probe() -> None:
            self._root.mkdir(mode=0o700, parents=True, exist_ok=True)
            self._persist([], None, b"ok")

        try:
            await asyncio.to_thread(probe)
        except OSError as err:
            raise StorageError("Cannot write in the local storage directory") from err

    async def async_write_file(self, rel_path: str, data: bytes, content_type: str) -> None:
        parts = _path_parts(rel_path)

        # A cancelled await cannot stop a filesystem write running in a thread.
        write = asyncio.create_task(asyncio.to_thread(self._persist, parts[:-1], parts[-1], data))
        try:
            await asyncio.shield(write)
        except asyncio.CancelledError:
            await asyncio.gather(write, return_exceptions=True)
            raise
        except OSError as err:
            raise StorageError("Could not write a local collector artifact") from err

    def _persist(self, parents: list[str], target: str | None, data: bytes) -> None:
        # Keep each lookup and the final publish relative to pinned directories so
        # replacing one of their pathnames with a symlink cannot redirect writes.
        with ExitStack() as stack:
            parent_fd = os.open(self._root, _LOCAL_DIR_FLAGS)
            stack.callback(os.close, parent_fd)
            for segment in parents:
                with suppress(FileExistsError):
                    os.mkdir(segment, mode=0o700, dir_fd=parent_fd)
                parent_fd = os.open(segment, _LOCAL_DIR_FLAGS, dir_fd=parent_fd)
                stack.callback(os.close, parent_fd)

            temporary = f".collector-{uuid4().hex}"
            file_fd = os.open(temporary, _LOCAL_FILE_FLAGS, 0o600, dir_fd=parent_fd)
            published = False
            try:
                try:
                    with os.fdopen(file_fd, "wb", closefd=False) as file:
                        file.write(data)
                    os.fsync(file_fd)
                finally:
                    os.close(file_fd)
                if target is not None:
                    os.replace(temporary, target, src_dir_fd=parent_fd, dst_dir_fd=parent_fd)
                    published = True
            finally:
                if not published:
                    with suppress(FileNotFoundError):
                        os.unlink(temporary, dir_fd=parent_fd)


class WebDavStorageBackend(StorageBackend):
    """Store artifacts on a WebDAV collection, without following redirects."""

    def __init__(self, session: ClientSession, *, url: str, username: str = "", password: str = "") -> None:
        try:
            parsed = URL(url.strip())
            if (parsed.scheme not in ("http", "https") or not parsed.host or parsed.user is not None
                    or parsed.query_string or parsed.fragment):
                raise ValueError
            self._url = str(parsed).rstrip("/")
            if ":" in username or (password and not username):
                raise ValueError
            self._headers = {}
            if username:
                encoded = b64encode(f"{username}:{password}".encode()).decode("ascii")
                self._headers["Authorization"] = f"Basic {encoded}"
        except ValueError as err:
            raise StorageError("Invalid WebDAV URL or username") from err
        self._session = session
        self._timeout = ClientTimeout(total=15)

    def _target(self, parts: list[str]) -> str:
        return f"{self._url}/{'/'.join(quote(part, safe='') for part in parts)}"

    async def _request(
        self, method: str, parts: list[str], expected: tuple[int, ...], *,
        data: bytes | None = None, content_type: str | None = None,
    ) -> None:
        headers = self._headers if content_type is None else {**self._headers, "Content-Type": content_type}
        try:
            async with self._session.request(
                method, self._target(parts), headers=headers, timeout=self._timeout, allow_redirects=False, data=data,
            ) as response:
                if response.status not in expected:
                    raise StorageError(f"WebDAV {method} failed (HTTP {response.status})")
        except (ClientError, TimeoutError) as err:
            raise StorageError(f"WebDAV {method} could not complete") from err

    async def async_test_connection(self) -> None:
        probe = f".collector-{uuid4().hex}"
        await self.async_write_file(probe, b"ok", "application/octet-stream")
        await self._request("DELETE", [probe], (200, 202, 204))

    async def async_write_file(self, rel_path: str, data: bytes, content_type: str) -> None:
        parts = _path_parts(rel_path)
        for depth in range(1, len(parts)):
            await self._request("MKCOL", parts[:depth], (200, 201, 204, 405))
        await self._request("PUT", parts, (200, 201, 204), data=data, content_type=content_type)


class SmbStorageBackend(StorageBackend):
    """Store artifacts over SMB using a dedicated connection cache."""

    def __init__(
        self, *, host: str, share: str, base_path: str = "", username: str = "", password: str = "",
        port: int = DEFAULT_SMB_PORT, encrypt: bool = True,
    ) -> None:
        self._host = host.strip()
        if not self._host or any(char in self._host for char in "/\\@:\0 \t\r\n"):
            raise StorageError("Invalid SMB server name")
        if "/" in share:
            raise StorageError("Invalid SMB share name")
        self._base = _path_parts(share.strip())
        if not username.strip() or not password:
            raise StorageError("SMB needs explicit storage credentials")
        if base_path:
            self._base.extend(_path_parts(base_path))
        self._cache: dict = {}
        self._connection = {
            "port": port, "encrypt": True if encrypt else None, "connection_timeout": 10, "connection_cache": self._cache,
            "username": username, "password": password,
        }
        self._lock = Lock()
        self._closed = False

    @staticmethod
    def _client() -> tuple[Any, tuple[type[Exception], ...]]:
        # smbclient is provided by smbprotocol, not the similarly named PyPI package.
        try:
            import smbclient
            from smbprotocol.exceptions import SMBException
        except ImportError as err:
            raise MissingSmbDependency("Install smbprotocol in the Home Assistant Core environment for SMB") from err
        return smbclient, (OSError, SMBException)

    def _unc(self, parts: list[str]) -> str:
        return "\\\\" + "\\".join([self._host, *self._base, *parts])

    def _reset(self, client: Any) -> None:
        client.reset_connection_cache(fail_on_error=False, connection_cache=self._cache)

    def _run(self, operation: Callable[[Any], None]) -> None:
        client, errors = self._client()
        with self._lock:
            if self._closed:
                raise StorageError("SMB storage is no longer active")
            try:
                operation(client)
            except errors:
                self._reset(client)
                try:
                    operation(client)
                except errors as err:
                    self._reset(client)
                    raise StorageError("Could not write to the SMB share") from err

    def _write(self, client: Any, parts: list[str], data: bytes) -> None:
        if len(self._base) + len(parts) > 2:
            client.makedirs(self._unc(parts[:-1]), exist_ok=True, **self._connection)
        with client.open_file(self._unc(parts), mode="wb", **self._connection) as file:
            file.write(data)

    async def async_test_connection(self) -> None:
        probe = [f".collector-{uuid4().hex}"]

        def test(client: Any) -> None:
            self._write(client, probe, b"ok")
            client.remove(self._unc(probe), **self._connection)

        try:
            await asyncio.to_thread(self._run, test)
        finally:
            await asyncio.to_thread(self._close_cache, False)

    async def async_write_file(self, rel_path: str, data: bytes, content_type: str) -> None:
        parts = _path_parts(rel_path)
        await asyncio.to_thread(self._run, lambda client: self._write(client, parts, data))

    async def async_close(self) -> None:
        """Release the sessions owned by this backend, never HA's shared SMB sessions."""
        await asyncio.to_thread(self._close_cache, True)

    def _close_cache(self, permanent: bool) -> None:
        with self._lock:
            if permanent:
                self._closed = True
            if self._cache:
                client, _ = self._client()
                self._reset(client)


def build_backend(config: dict[str, Any], session: ClientSession) -> StorageBackend:
    """Build the backend selected by the options flow."""
    kind = config.get(CONF_BACKEND, "local")
    if kind == "local":
        return LocalStorageBackend(config.get(CONF_PATH, DEFAULT_LOCAL_PATH))
    credentials = {"username": config.get(CONF_USERNAME, ""), "password": config.get(CONF_PASSWORD, "")}
    if kind == "webdav":
        return WebDavStorageBackend(session, url=config[CONF_URL], **credentials)
    if kind == "smb":
        return SmbStorageBackend(
            host=config[CONF_HOST], share=config[CONF_SHARE], base_path=config.get(CONF_PATH, ""),
            port=config.get(CONF_PORT, DEFAULT_SMB_PORT), encrypt=config.get(CONF_ENCRYPT, True), **credentials,
        )
    raise StorageError("Unknown collector storage backend")
