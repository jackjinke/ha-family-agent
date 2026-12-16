"""Configuration and artifact constants for the opt-in collector."""

from datetime import UTC, datetime

from ..const import DOMAIN

CONF_ENABLED = "collector_enabled"
CONF_BACKEND = "collector_backend"
CONF_INGEST_TOKEN = "collector_ingest_token"
CONF_PATH = "collector_storage_path"
CONF_URL = "collector_webdav_url"
CONF_HOST = "collector_smb_host"
CONF_PORT = "collector_smb_port"
CONF_SHARE = "collector_smb_share"
CONF_ENCRYPT = "collector_smb_encrypt"
CONF_USERNAME = "collector_storage_username"
CONF_PASSWORD = "collector_storage_password"

DEFAULT_ENABLED = False
DEFAULT_LOCAL_PATH = "/media/ha_family_agent"
DEFAULT_SMB_PORT = 445
BACKENDS = ("local", "webdav", "smb")
MAX_AUDIO_BYTES = 2 * 1024 * 1024
WAV_HEADER_BYTES = 44
SAMPLE_RATE = 16000
SAMPLE_WIDTH = 2
CHANNELS = 1
UPLOAD_API_PATH = f"/api/{DOMAIN}/collector/upload"
SIGNAL_COLLECTOR_UPDATED = f"{DOMAIN}_collector_updated"


def artifact_prefix(node_id: str, timestamp: datetime, artifact_id: str, *, near_miss: bool = False) -> str:
    """Return the common relative path stem for an upload or a pipeline run."""
    utc = timestamp.astimezone(UTC)
    folder = "/nearmiss" if near_miss else ""
    return f"{node_id}/{utc:%Y-%m-%d}{folder}/{utc:%Y%m%dT%H%M%S.%fZ}_{artifact_id}"
