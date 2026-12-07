#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

fail=0
err() {
  echo "FAIL: $*" >&2
  fail=1
}

# 1. Required root manifests & license
for req in LICENSE README.md README.zh-CN.md AGENTS.md GLOSSARY.md DESIGN.md repository.yaml hacs.json; do
  [[ -f "$req" ]] || err "Missing required root file: $req"
done

# 2. HAOS Supervisor invariant: Supervisor scans recursively (excluding hidden dirs and rootfs/)
#    for config.yaml, config.yml, and config.json. Only ./family_agent/config.yaml is allowed.
while IFS= read -r cfg; do
  if [[ "$cfg" != "./family_agent/config.yaml" ]]; then
    err "HAOS Supervisor violation: unexpected add-on manifest at $cfg (only ./family_agent/config.yaml is allowed)"
  fi
done < <(find . \
  \( -path './.*' -o -path '*/.*' -o -name 'rootfs' \) -prune -o \
  -type f \( -name 'config.yaml' -o -name 'config.yml' -o -name 'config.json' \) -print)

# 3. HACS invariant: at most one integration directory under custom_components/, named ha_family_agent
if [[ -d custom_components ]]; then
  while IFS= read -r comp; do
    if [[ "$comp" != "custom_components/ha_family_agent" ]]; then
      err "HACS violation: unexpected integration directory $comp (only custom_components/ha_family_agent is allowed)"
    fi
  done < <(find custom_components -mindepth 1 -maxdepth 1 -type d)
fi

# 4. Forbidden private/secret/binary artifacts (aligned with .gitignore)
while IFS= read -r art; do
  base="$(basename "$art")"
  # Allow explicitly named non-secret example templates (e.g., .env.example)
  if [[ "$base" == ".env.example" ]]; then
    continue
  fi
  err "Forbidden private, secret, or binary artifact present: $art"
done < <(find . \
  \( -path './.git' -o -path './.venv' \) -prune -o \
  \( \
    -path '*/secrets/*' \
    -o -name 'secrets.yaml' -o -name 'secrets.yml' \
    -o -name '.env' -o -name '.env.*' -o -name '*.env' \
    -o -name '*.local.yaml' -o -name '*.local.yml' \
    -o -name '*.wav' -o -name '*.flac' -o -name '*.mp3' -o -name '*.pcm' \
    -o -name '*.tflite' -o -name '*.onnx' \
    -o -name '*.db' -o -name '*.db-wal' -o -name '*.db-shm' -o -name '*.db-journal' \
    -o -name '*.sqlite' -o -name '*.sqlite-wal' -o -name '*.sqlite-shm' -o -name '*.sqlite-journal' \
    -o -name '*.sqlite3' -o -name '*.sqlite3-wal' -o -name '*.sqlite3-shm' -o -name '*.sqlite3-journal' \
    -o -name '*.key' -o -name '*.pem' \
  \) -print)

# 5. Reject RFC 1918 private IP literals in text files (use RFC 5737 192.0.2.x / 198.51.100.x / 203.0.113.x in examples)
PRIVATE_IP_RE='(^|[^0-9])(10\.[0-9]{1,3}\.[0-9]{1,3}\.[0-9]{1,3}|192\.168\.[0-9]{1,3}\.[0-9]{1,3}|172\.(1[6-9]|2[0-9]|3[0-1])\.[0-9]{1,3}\.[0-9]{1,3})([^0-9]|$)'
while IFS= read -r f; do
  [[ "$f" == "scripts/check-public-hygiene.sh" ]] && continue
  if grep -En "$PRIVATE_IP_RE" "$f" >/dev/null 2>&1; then
    err "Private RFC 1918 IP literal found in $f (use RFC 5737 documentation IPs in public examples)"
  fi
done < <(find . \( -path './.git' -o -path './.venv' \) -prune -o -type f -print | sed 's|^\./||')

# 6. Reject obvious leaked credential patterns
SECRET_RE='(BEGIN (RSA |EC |OPENSSH )?PRIVATE KEY|sk-[A-Za-z0-9]{20,}|ghp_[A-Za-z0-9]{20,}|eyJhbGciOi)'
while IFS= read -r f; do
  [[ "$f" == "scripts/check-public-hygiene.sh" ]] && continue
  if grep -En "$SECRET_RE" "$f" >/dev/null 2>&1; then
    err "Potential secret or private key material found in $f"
  fi
done < <(find . \( -path './.git' -o -path './.venv' \) -prune -o -type f -print | sed 's|^\./||')

# 7. Validate JSON and YAML syntax (fail closed if PyYAML is unavailable)
python3 - <<'PY' || fail=1
import json, pathlib, sys
try:
    import yaml
except ImportError:
    print(
        "FAIL: PyYAML is required for YAML validation. "
        "Run via: uv run --with pyyaml ./scripts/check-public-hygiene.sh",
        file=sys.stderr,
    )
    sys.exit(1)

root = pathlib.Path(".")
for p in sorted(root.rglob("*.json")):
    if ".git" in p.parts or ".venv" in p.parts:
        continue
    try:
        json.loads(p.read_text(encoding="utf-8"))
    except Exception as exc:
        print(f"FAIL: invalid JSON in {p}: {exc}", file=sys.stderr)
        sys.exit(1)

class _ESPHomeSafeLoader(yaml.SafeLoader):
    pass

for _tag in ("!include", "!secret", "!lambda", "!extend", "!remove", "!force"):
    _ESPHomeSafeLoader.add_constructor(
        _tag,
        lambda loader, node, _t=_tag: (
            loader.construct_scalar(node)
            if isinstance(node, yaml.ScalarNode)
            else loader.construct_sequence(node)
            if isinstance(node, yaml.SequenceNode)
            else loader.construct_mapping(node)
        ),
    )

for ext in ("*.yaml", "*.yml"):
    for p in sorted(root.rglob(ext)):
        if ".git" in p.parts or ".venv" in p.parts:
            continue
        try:
            loader = _ESPHomeSafeLoader if (len(p.parts) > 0 and p.parts[0] == "firmware") else yaml.SafeLoader
            yaml.load(p.read_text(encoding="utf-8"), Loader=loader)
        except Exception as exc:
            print(f"FAIL: invalid YAML in {p}: {exc}", file=sys.stderr)
            sys.exit(1)
PY

if [[ "$fail" -ne 0 ]]; then
  exit 1
fi
echo "OK: public hygiene and packaging checks passed."
