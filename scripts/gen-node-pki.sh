#!/usr/bin/env bash
# Generate a local PKI (ECDSA P-256 CA + TLS Server Cert + per-node mTLS client certs)
# and an optional RSA-3072 ESPHome signed_ota_verification key (zero hardware eFuse).
#
# Usage:
#   ./scripts/gen-node-pki.sh --out /path/to/private/secrets/pki \
#       --san "IP:192.0.2.10,DNS:family-agent.local" [--with-signing-key] [--client <node_id>] [--force]
set -euo pipefail

OUT_DIR=""
SAN="DNS:family-agent.local"
COMMON_NAME="HA Family Agent LAN Hub"
CA_DAYS=3650
SERVER_DAYS=1095
WITH_SIGNING_KEY=0
CLIENT_ID=""
FORCE=0

while [[ $# -gt 0 ]]; do
  case "$1" in
    --out) OUT_DIR="$2"; shift 2 ;;
    --san) SAN="$2"; shift 2 ;;
    --cn) COMMON_NAME="$2"; shift 2 ;;
    --ca-days) CA_DAYS="$2"; shift 2 ;;
    --server-days) SERVER_DAYS="$2"; shift 2 ;;
    --with-signing-key) WITH_SIGNING_KEY=1; shift ;;
    --client) CLIENT_ID="$2"; shift 2 ;;
    --force) FORCE=1; shift ;;
    -h|--help)
      sed -n '2,9p' "$0"
      exit 0
      ;;
    *) echo "Unknown argument: $1" >&2; exit 2 ;;
  esac
done

if [[ -z "$OUT_DIR" ]]; then
  echo "ERROR: --out <directory> is required" >&2
  exit 2
fi

umask 077
install -d -m 700 "$OUT_DIR"

if [[ -f "$OUT_DIR/ca.key" && "$FORCE" -ne 1 ]]; then
  echo "CA already exists in $OUT_DIR (pass --force to regenerate)." >&2
else
  openssl ecparam -name prime256v1 -genkey -noout -out "$OUT_DIR/ca.key"
  chmod 600 "$OUT_DIR/ca.key"
  openssl req -x509 -new -nodes -key "$OUT_DIR/ca.key" -sha256 -days "$CA_DAYS" \
    -subj "/CN=HA Family Agent LAN Root CA" \
    -addext "basicConstraints=critical,CA:TRUE,pathlen:0" \
    -addext "keyUsage=critical,keyCertSign,cRLSign" \
    -out "$OUT_DIR/ca.crt"
  chmod 644 "$OUT_DIR/ca.crt"
fi

if [[ ! -f "$OUT_DIR/server.key" || "$FORCE" -eq 1 ]]; then
  TMP_EXT=$(mktemp)
  trap 'rm -f "$TMP_EXT" "$OUT_DIR/server.csr" "$OUT_DIR/client.csr" 2>/dev/null || true' EXIT
  cat > "$TMP_EXT" <<EOF
basicConstraints=critical,CA:FALSE
keyUsage=critical,digitalSignature,keyEncipherment
extendedKeyUsage=serverAuth
subjectAltName=${SAN}
EOF
  openssl ecparam -name prime256v1 -genkey -noout -out "$OUT_DIR/server.key"
  chmod 600 "$OUT_DIR/server.key"
  openssl req -new -key "$OUT_DIR/server.key" -subj "/CN=${COMMON_NAME}" -out "$OUT_DIR/server.csr"
  openssl x509 -req -in "$OUT_DIR/server.csr" -CA "$OUT_DIR/ca.crt" -CAkey "$OUT_DIR/ca.key" \
    -CAcreateserial -out "$OUT_DIR/server.crt" -days "$SERVER_DAYS" -sha256 -extfile "$TMP_EXT"
  chmod 644 "$OUT_DIR/server.crt"
  rm -f "$OUT_DIR/server.csr" "$TMP_EXT"
fi

if [[ -n "$CLIENT_ID" ]]; then
  if [[ ! "$CLIENT_ID" =~ ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$ ]]; then
    echo "ERROR: invalid --client ID '$CLIENT_ID'" >&2
    exit 2
  fi
  case "$CLIENT_ID" in
    ca|server|clients|ota-signing-key)
      echo "ERROR: reserved --client ID '$CLIENT_ID'" >&2
      exit 2
      ;;
  esac
  CLIENT_DIR="$OUT_DIR/clients"
  install -d -m 700 "$CLIENT_DIR"
  if [[ -f "$CLIENT_DIR/${CLIENT_ID}.key" && "$FORCE" -ne 1 ]]; then
    echo "ERROR: client key $CLIENT_DIR/${CLIENT_ID}.key already exists (pass --force to overwrite)" >&2
    exit 1
  fi
  TMP_CEXT=$(mktemp)
  TMP_CCSR=$(mktemp)
  trap 'rm -f "$TMP_CEXT" "$TMP_CCSR" 2>/dev/null || true' EXIT
  cat > "$TMP_CEXT" <<EOF
basicConstraints=critical,CA:FALSE
keyUsage=critical,digitalSignature
extendedKeyUsage=clientAuth
EOF
  openssl ecparam -name prime256v1 -genkey -noout -out "$CLIENT_DIR/${CLIENT_ID}.key"
  chmod 600 "$CLIENT_DIR/${CLIENT_ID}.key"
  openssl req -new -key "$CLIENT_DIR/${CLIENT_ID}.key" -subj "/CN=${CLIENT_ID}" -out "$TMP_CCSR"
  openssl x509 -req -in "$TMP_CCSR" -CA "$OUT_DIR/ca.crt" -CAkey "$OUT_DIR/ca.key" \
    -CAcreateserial -out "$CLIENT_DIR/${CLIENT_ID}.crt" -days "$SERVER_DAYS" -sha256 -extfile "$TMP_CEXT"
  chmod 644 "$CLIENT_DIR/${CLIENT_ID}.crt"
  rm -f "$TMP_CCSR" "$TMP_CEXT"
fi

if [[ "$WITH_SIGNING_KEY" -eq 1 ]]; then
  if [[ ! -f "$OUT_DIR/ota-signing-key.pem" || "$FORCE" -eq 1 ]]; then
    openssl genrsa -out "$OUT_DIR/ota-signing-key.pem" 3072
    chmod 600 "$OUT_DIR/ota-signing-key.pem"
  fi
fi

echo "LAN OTA PKI ready in $OUT_DIR (SAN=${SAN})"
openssl x509 -in "$OUT_DIR/server.crt" -noout -subject -issuer -dates -ext subjectAltName
