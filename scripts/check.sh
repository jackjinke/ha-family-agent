#!/usr/bin/env bash
# Runs every verification gate. GitHub runs no CI, so .githooks/pre-push calls this before each push.
# Arguments are passed to check-public-hygiene.sh.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."

step() { printf '\n[check] %s\n' "$1"; }

step "Public hygiene and packaging"
uv run --with pyyaml ./scripts/check-public-hygiene.sh "$@"

step "Hub (family_agent)"
(cd family_agent && go vet ./... && go test -race ./...)

step "Linux node firmware (firmware/linux)"
(cd firmware/linux && go vet ./... && go test -race ./...)

step "HA integration (custom_components/ha_family_agent)"
uv run --with pytest --with aiohttp --with pyyaml pytest -q custom_components/ha_family_agent/tests/

step "Wake-word toolkit (wakeword)"
(cd wakeword && PYTHONPATH=src uv run --with pytest --with pyyaml pytest -q tests/)

printf '\n[check] All checks passed.\n'
