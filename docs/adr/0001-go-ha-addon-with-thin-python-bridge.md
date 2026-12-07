# 0001: Go HA Local Add-on with Thin Python HA Bridge

We run the Family Agent hub as a single-binary Go Home Assistant Local Add-on backed by a single SQLite WAL file, paired with a ~250-line Python HACS integration (`custom_components/ha_family_agent/`) that forwards HA streaming Assist turns and optional audio collection.

## Considered Options

- **Pure Python HA custom integration or Python Add-on**: shares HA's language, but carries ~100–150 MB baseline RAM, tight coupling to monthly HA Core internal API churn when run in-process, and higher runtime dependency maintenance on constrained HAOS VMs.
- **TypeScript + `pi-durable` (Node/Bun)**: provides durable multi-conversation checkpointing out of the box, but targets long-running coding/research workflows rather than sub-second voice streaming and multi-node proximity arbitration, stays explicitly experimental across releases, and carries ~100–200 MB RAM.
- **Rust Add-on (`tokio` + `axum` + `rusqlite`)**: matches or slightly improves RAM (~15–35 MB) and avoids CGO for future local ONNX speaker embeddings, at the cost of slower incremental iteration and heavier async stream ergonomics for an I/O-orchestration service.

## Consequences

- Runtime memory stays ~20–45 MB on CPU-only HAOS VMs with zero external database, broker, or cache containers, and Supervisor provides lifecycle management, automatic `/data/` backups, Ingress auth, and `SUPERVISOR_TOKEN` for <2 ms local HA API calls.
- All compilation occurs off-device (dev workstation or GitHub Actions multi-arch builds); HAOS only pulls prebuilt images or copies a compiled binary.
- When Phase 2 adds optional CPU ONNX speaker embeddings (`sherpa-onnx` / `onnxruntime`), the Go Add-on container will bundle the shared `libonnxruntime` library with CGO in its Docker build stage rather than remaining `CGO_ENABLED=0`.
