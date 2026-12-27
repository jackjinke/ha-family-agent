#!/bin/sh
# Idempotent launcher for a rooted Sonos Beam Gen2 (S31) running stock dm-verity OS.
# Bind this script to a dedicated restricted SSH trigger key in authorized_keys:
#   no-port-forwarding,no-agent-forwarding,no-pty,command="/bin/sh /jffs/family-agent/ensure_running.sh" <pubkey>
set -eu

BASE_DIR="/jffs/family-agent"
SRC_BIN="${BASE_DIR}/family-agent-satellite"
CFG_FILE="${BASE_DIR}/satellite.yaml"
ENV_FILE="${BASE_DIR}/satellite.env"
RUN_BIN="/dev/family-agent-satellite"
PID_FILE="/dev/shm/family-agent-satellite.pid"
LOG_FILE="/dev/shm/family-agent-satellite.log"
ALSA_CFG="/dev/shm/family_agent_asound.conf"

if [ ! -f "$SRC_BIN" ] || [ ! -f "$CFG_FILE" ]; then
  echo "missing satellite payload under ${BASE_DIR}" >&2
  exit 1
fi

if [ -f "$PID_FILE" ]; then
  OLD_PID="$(cat "$PID_FILE" 2>/dev/null || true)"
  if [ -n "$OLD_PID" ] && kill -0 "$OLD_PID" 2>/dev/null; then
    if [ -r "/proc/${OLD_PID}/comm" ] && grep -q "family-agent" "/proc/${OLD_PID}/comm" 2>/dev/null; then
      exit 0
    fi
  fi
fi

# /jffs and /dev/shm are mounted noexec; /dev is rw devtmpfs without noexec.
if [ ! -x "$RUN_BIN" ] || ! cmp -s "$SRC_BIN" "$RUN_BIN" 2>/dev/null; then
  TMP_BIN="${RUN_BIN}.tmp.$$"
  cp "$SRC_BIN" "$TMP_BIN"
  chmod 0700 "$TMP_BIN"
  mv -f "$TMP_BIN" "$RUN_BIN"
fi

if [ -f "$ENV_FILE" ]; then
  # shellcheck disable=SC1090
  . "$ENV_FILE"
fi

export GLIBC_TUNABLES="glibc.rtld.optional_static_tls=65536"
export ALSA_CONFIG_PATH="$ALSA_CFG"

# Route Go structured logs to a size-capped rotating log file (-log-file, <=1 MiB total)
# and discard raw C library stdout/stderr (libsveafe.so emits verbose periodic AFE RTF lines)
# while fully detaching fds so SSH command= sessions close immediately.
if command -v setsid >/dev/null 2>&1; then
  setsid "$RUN_BIN" -config "$CFG_FILE" -log-file "$LOG_FILE" </dev/null >/dev/null 2>&1 &
elif command -v nohup >/dev/null 2>&1; then
  nohup "$RUN_BIN" -config "$CFG_FILE" -log-file "$LOG_FILE" </dev/null >/dev/null 2>&1 &
else
  "$RUN_BIN" -config "$CFG_FILE" -log-file "$LOG_FILE" </dev/null >/dev/null 2>&1 &
fi
NEW_PID=$!
echo "$NEW_PID" >"$PID_FILE"
exit 0
