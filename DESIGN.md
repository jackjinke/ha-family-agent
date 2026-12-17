# HA Family Agent — Architecture & Design Contract

This document specifies the target architecture, module interfaces, seams, storage schema, security invariants, and phased delivery plan for **HA Family Agent**. Canonical terms follow [`GLOSSARY.md`](./GLOSSARY.md).

---

## 1. Goals, Non-Goals & Operational Envelope

### Goals
1. **Constrained 24/7 HAOS Runtime**: Run alongside Home Assistant Core inside a CPU-only HAOS VM (`~20–45 MB` resident RAM, single SQLite WAL file, zero external databases/brokers, zero on-device compilation).
2. **Multi-Room & Multi-Node Proximity**: Support multiple **Nodes** across **Rooms**, including multiple **Nodes** in one open area (e.g., living room + dining area) sharing an **Acoustic Group** so **Wake Arbitration** selects the single **Node** with the strongest measured speech signal above local noise floor (typically closest to the speaker).
3. **Extensible Multi-Member Household & Open Wake**: Support arbitrary **Member** rosters (e.g., 3+ `adult`, 2+ `senior`, 1+ `child`, dynamically extensible) with role-tuned UX and isolated personal memory, while guaranteeing that **Unenrolled**, **Ambiguous**, and unverified self-claimed voices always remain able to wake and operate under one restrictive safe policy.
4. **Fail-Closed Home Assistant Actuation**: Keep Home Assistant as the deterministic device bus while enforcing household safety invariants declaratively via `Guard Policy` (`ha-policy.yaml`) rather than hardcoding home-specific entities or scripts in source code.
5. **Natural, Low-Latency Voice Interaction**: Support OpenAI's **Responses API** (`/v1/responses`) streaming loop, conversation-scoped continuous dialogue, and pre-cached same-voice **Placeholder** audio to mask slow tools, starting with MiMo ASR/TTS and swapping cleanly to full-streaming WebSocket speech providers in Phase 2.
6. **Self-Contained Open-Source Distribution**: Deliver a clean Apache-2.0 monorepo usable directly by external adopters (HAOS Add-on + HACS Integration + ESPHome Firmware + Wake-Word Training/HIL Toolkit) and cleanly consumed via private overlays.

### Explicit Non-Goals
- Running local LLMs, large Whisper models, or heavy neural TTS inside the HAOS VM.
- Replacing Home Assistant's device drivers, entity registry, or physical safety automations.
- Hardcoding any single household's room names, entity IDs, wake-word phrase, or recordings in this repository.
- Introducing heavy agent orchestration frameworks (e.g., LangChain/LangGraph) or speculative multi-layer abstractions.

---

## 2. System Architecture: Six Deep Modules, One Pure Domain Package & Four Real Seams

Following deep-module design, the Go hub concentrates complexity inside **six deep modules** with small, testable interfaces. Shared value types live in one zero-dependency root package (`internal/domain`, stdlib `time` only) so every package import flows strictly one way with zero compile-time cycles. External I/O crosses exactly **four real seams**—each justified by at least two concrete adapters (production adapters and/or offline E2E fakes).

```mermaid
flowchart TB
    subgraph TransportSeam["Seam 1: Transport (Ingress)"]
        T1["ha_bridge\nPhase 1: HTTP/SSE from HACS Bridge\n(Conversation + STT + TTS proxies)"]
        T2["direct_ws\nPhase 2: LAN WebSocket from ESP32-S3 Nodes"]
    end

    subgraph DeepModules["Go Core — Six Deep Modules (all depend inward on internal/domain)"]
        NODE["node\nTopology, Acoustic Group 150ms\nWake Arbitration, Announce Routing"]
        ID["identity\nSpeaker Identity, Role Policy,\nOpen-Wake Unenrolled Fallback"]
        MEM["memory\nSQLite WAL+FTS5 Scoped Memory,\nSensitivity Filter, Async Curator"]
        SCH["scheduler\nPersisted Timers, Cron Reminders,\nHA Event Triggers, Quiet Hours"]
        BRAIN["brain\nResponses API Stateless Replay,\n400ms Placeholder Gate, Turn FSM"]
        TOOLS["tools\nRole Tool Intersection, Declarative\nhaguard Engine, Built-in & MCP"]
    end

    subgraph EgressSeams["Seams 2–4: Egress"]
        LLM["Seam 2: LLM\nOpenAI Responses API | Test Fake"]
        SPEECH["Seam 3: Speech\nMiMo (+Cached Placeholders) | Streaming WS"]
        HOME["Seam 4: HomeBus\nHA Supervisor API+WS | In-Memory Fake"]
    end

    T1 & T2 --> NODE & ID & BRAIN
    BRAIN --> MEM & TOOLS & LLM & SPEECH
    SCH --> NODE & HOME & SPEECH
    TOOLS --> MEM & SCH & HOME
```

### Strictly Acyclic Go Package Import Graph
- `internal/domain`: stdlib only (`time`); immutable value types, enums, and authorization descriptors (no I/O, no interfaces).
- `internal/store`: stdlib `database/sql` + SQLite driver; shared DB opener, pragmas, and schema migrations.
- `internal/node`: imports `domain`, `store`, `homebus`.
- `internal/identity`: imports `domain`, `store`.
- `internal/memory`: imports `domain`, `store`, `llm` (async curator client only).
- `internal/scheduler`: imports `domain`, `store`, `node`, `homebus`, `speech`.
- `internal/tools`: imports `domain`, `memory`, `scheduler`, `homebus`.
- `internal/brain`: imports `domain`, `memory`, `tools`, `llm`, `speech`.
- `internal/transport`: imports `domain`, `node`, `identity`, `brain`, `speech`.

### Anti-Patterns Deliberately Avoided
- **No Repository/Service/Controller pass-through tiers**: `memory`, `scheduler`, `node`, and `identity` own their SQLite tables and queries directly over `internal/store`.
- **No untyped global event bus**: Turn streaming flows over explicit typed Go channels (`<-chan TurnEvent`); internal calls are direct Go methods traceable in one jump.
- **No speculative seams**: `identity` does not expose a separate `VoiceprintEngine` seam in Phase 1; Phase 2 adds optional CPU ONNX embeddings inside `identity` without changing its callers.

---

## 3. Core Go Module Interfaces & Invariants

All runtime operations accept `context.Context` as their first parameter. Cancelling a turn's `ctx` (e.g., hardware `Key1` cancel or client disconnect) aborts **in-flight hub work** (upstream Responses API SSE streams, pending/cancellable tool executions, queued speech synthesis/playback) within `< 100 ms`. An actuation request already accepted by Home Assistant Core cannot be rolled back by context cancellation.

### 3.0 `internal/domain` — Zero-Dependency Shared Value Types

```go
package domain

import "time"

type Role string

const (
    RoleAdult      Role = "adult"
    RoleSenior     Role = "senior"
    RoleChild      Role = "child"
    RoleUnenrolled Role = "unenrolled"
)

type PrivacyLevel string

const (
    PrivacyPublic  PrivacyLevel = "public"
    PrivacyPrivate PrivacyLevel = "private"
    PrivacyChild   PrivacyLevel = "child"
)

type IdentityKind string

const (
    IdentityIdentified IdentityKind = "identified"
    IdentityAmbiguous  IdentityKind = "ambiguous"
    IdentityUnenrolled IdentityKind = "unenrolled"
)

type MemoryScope string

const (
    ScopeRoom      MemoryScope = "room"
    ScopeHousehold MemoryScope = "household"
    ScopeMember    MemoryScope = "member"
    ScopeSession   MemoryScope = "session"
)

type Sensitivity string

const (
    SensitivityNormal  Sensitivity = "normal"
    SensitivityPrivate Sensitivity = "private"
)

type ScopeTarget struct {
    Scope   MemoryScope
    OwnerID string // room_id, "household", or member_id
}

type QuietWindow struct {
    Start     string // HH:MM local household time, empty if disabled
    End       string
    VolumePct int
}

// NodeProfile describes spatial placement, acoustic grouping, privacy ceiling, and UX pacing defaults.
// Rooms NEVER confer speaker authority.
type NodeProfile struct {
    VerifyWakeSpeaker            bool
    NodeID                       string
    RoomID                       string
    HAAreaID                     string
    AcousticGroupID              string
    PrivacyLevel                 PrivacyLevel
    DefaultSpeechPace            string // "normal" | "clear_slow"
    DefaultVADSilenceMS          int
    QuietHours                   QuietWindow
    OccupancyEntity              string   // anonymous room occupancy (skip empty rooms only; never proves a member)
    AssistEntityID               string   // HA assist_satellite.* entity for announcements
    AmbientMediaEntities         []string // media entities checked by wake_verify.require_when_media_playing
    AmbientMediaInactiveSwitches []string // switches that suppress ambient media checks when "on"
}

// WriteAuthority is server-derived from identity + node and constrains all memory mutations and curation.
type WriteAuthority struct {
    AllowedWriteScopes []ScopeTarget // empty for Unenrolled/Ambiguous -> no durable writes or curation
    AllowPrivateWrite  bool
    CanSupersede       bool
    SourceNodeID       string
    SourceTurnID       string
}

type Policy struct {
    AllowedReadScopes  []ScopeTarget // explicit (scope, owner) tuples authorized for read
    AllowPrivateMemory bool          // false unless Identified + room PrivacyLevel == PrivacyPrivate
    WriteAuthority     WriteAuthority
    SpeechPace         string        // "normal" | "clear_slow"
    VADSilenceMS       int           // e.g., 900ms adult, 1400ms senior, 1100ms child
    MaxFollowUpTurns   int           // bounded per-conversation cap
    ToolRole           Role          // evaluated by tools/haguard
}

type SpeakerContext struct {
    Kind        IdentityKind
    MemberID    string  // non-empty only when Kind == IdentityIdentified
    DisplayName string
    Role        Role
    Confidence  float64 // 0.0..1.0
    Source      string  // "voiceprint" | "ha_user" | "fallback"
    Policy      Policy
}

type TargetSpec struct {
    Scope    string // "node" | "room" | "household" | "member_presence"
    TargetID string // node_id, room_id, or member_id
    Priority string // "normal" | "urgent" (urgent bypasses quiet-hour deferral)
}
```

### 3.1 `internal/node` — Topology, Proximity Wake Arbitration & Routing

```go
type WakeClaim struct {
    NodeID          string
    AcousticGroupID string
    SpeechRMSdB     float64   // RMS energy during wake window (dBFS)
    NoiseFloordB    float64   // idle EMA noise floor prior to wake (dBFS)
    ReceivedAt      time.Time // monotonic hub receive timestamp (set by transport/hub, not node clock)
}

func (c WakeClaim) SNRdB() (float64, bool) {
    snr := c.SpeechRMSdB - c.NoiseFloordB
    if math.IsNaN(snr) || math.IsInf(snr, 0) {
        return 0, false
    }
    return snr, true
}

type ElectionResult struct {
    Won          bool
    GroupID      string
    WinnerNodeID string
    LeaseID      string    // non-empty only when Won == true; generation-scoped
    ExpiresAt    time.Time // lease deadline unless renewed or released
    Reason       string    // "single_node", "highest_snr", "tie_earliest", "lost_election", "group_busy", "invalid_signal"
}

type AnnouncementRoute struct {
    Nodes          []domain.NodeProfile
    FallbackNotify string // HA notify.* service when member_presence is unknown/ambiguous
    Deferred       bool   // true when held until next identified turn or quiet-hours end
}

type Manager interface {
    ClaimWake(ctx context.Context, claim WakeClaim) (ElectionResult, error)
    RenewLease(leaseID string) bool
    IsLeaseActive(leaseID string) bool
    ReleaseLease(leaseID string) // no-op if leaseID is stale or already expired
    Profile(nodeID string) (domain.NodeProfile, bool)
    RouteAnnouncement(ctx context.Context, spec domain.TargetSpec) (AnnouncementRoute, error)
}
```

**Invariants**:
- **Single-node fast path**: If `AcousticGroupID` contains only one online **Node**, `ClaimWake` immediately issues a generation-scoped `LeaseID` (`0 ms` election delay).
- **Multi-node election (`150 ms` default window, configurable `50–300 ms`)**: The first valid `WakeClaim` in an idle `AcousticGroupID` opens one election barrier. Competing claims arriving before the timer expires join the ballot. Election closes early once all online nodes in the group have claimed, or when the timer expires.
- **Transitive ballot & hub-clock tie-break**:
  1. Discard invalid/NaN/Inf SNR claims (`Reason: "invalid_signal"`).
  2. Compute `maxSNR = max(c.SNRdB())` across all valid claims in the ballot.
  3. Form the transitive top tie-band relative to `maxSNR`: `candidates = { c | maxSNR - c.SNRdB() <= 1.5 dB }`.
  4. Within `candidates`, pick the earliest **hub-observed `ReceivedAt`** (immune to ESP32 NTP skew), breaking any exact tie by deterministic lexicographic `NodeID`.
  5. Note accurately: this selects the **Node** with the strongest measured speech signal above local noise floor (typically closest to the speaker), not a mathematical guarantee of Euclidean distance in reflective rooms.
- **Lease ownership, silent-tool liveness, generation-fenced playback & crash recovery**: Only the active `LeaseID` may renew or release group ownership (`ReleaseLease` ignores delayed releases from prior turns). While a turn is running—including silent multi-round tool calls and TTS playback—the transport/turn runner heartbeats `RenewLease(leaseID)` every `TTL/3` (not solely on incoming audio frames). Rather than relying on a point-in-time `IsLeaseActive` check alone, every Phase 2 outbound audio frame and playback command is tagged with its `LeaseID` generation; releasing or expiring a lease immediately drains and invalidates all queued audio for that generation, and the playback sink drops any chunk whose `LeaseID` does not match the currently active lease at write time. If the winning node disconnects or crashes, the lease expires on WebSocket close or at `ExpiresAt` (default `30 s`). Late claims within `cooldown_ms` (`500 ms`) after election close return `Won: false, Reason: "group_busy"`.
- **Member-specific announcement routing (`member_presence`)**: Anonymous `NodeProfile.OccupancyEntity` proves only that *someone* is in a room and is used solely to skip empty rooms on `household` announcements. Routing a personal `member_presence` announcement requires a **member-specific presence proof**—either the member's configured `room_presence_entity` (e.g., BLE room tracker) or an `Identified` voice turn on a node within the last `5 min` with no conflicting room change. If the member's location is unknown or ambiguous, `RouteAnnouncement` **never** broadcasts to an arbitrary occupied room; it returns `FallbackNotify` (e.g., `notify.mobile_app_*`) or marks the announcement `Deferred` until the member next speaks.

### 3.2 `internal/identity` — Speaker Identity, Open Wake & Role Policy

```go
type IdentityInput struct {
    Node       domain.NodeProfile
    HAUserID   string // non-empty when authenticated via HA Companion App / web UI
    AudioPCM16 []byte // current sample only; raw 16 kHz mono PCM16
    Prior      *VoicePrincipal // nil for standalone recognition; never a policy or role
    TurnID     string
}

type Resolver interface {
    Resolve(ctx context.Context, in IdentityInput) domain.SpeakerContext
    UpsertMember(ctx context.Context, m MemberRecord) error
    EnrollSample(ctx context.Context, memberID string, pcm16k []byte) error
}
```

**Invariants**:
- **Open-wake guarantee**: `Resolve` never rejects an utterance due to unknown speaker.
- **Personal wake**: a private pronunciation bank (up to `MAX_TEMPLATES = 12` 4-window frame-cosine templates in Flash) can supply an additional wake signal on a scalar `direct_ws` Node. It reuses quantized acoustic features; both routes use the same Wake Arbitration. A template is not a voiceprint. Nothing about which template fired selects a Member Profile. Per-template thresholds, raw recordings and templates remain private. No enrollment or score is sent as speaker evidence.
- **Paired verification** ([ADR 0004](docs/adr/0004-wake-evidence-and-personal-delivery.md)): `wake_claim` accepts optional `confidence` (`"confident"` | `"candidate"`), `probe_unavailable` (`bool`), and an optional inline `pcm16_b64` wake probe (at most 64,000 bytes of decoded raw 16 kHz mono PCM16, no WAV header). When `verify_wake_speaker: true` is enabled and `wake_claim` already supplies `pcm16_b64`, the hub reuses that probe for speaker verification instead of requesting a post-grant upload; otherwise `wake_grant` requests `wake_probe: true` for one optional post-grant JSON `wake_probe` with matching `turn_id`, `lease_id`, `generation`, and `pcm16_b64`. Never append a wake probe to command ASR input, archive it as a command, or treat a wake score as an identity. Resolve while listening; retain only the preliminary result across a wake-only cue. Missing or uncertain evidence limits the first command to the restrictive policy. Recheck each spoken command in parallel with ASR. A different identified member after a verified wake is rejected (`voice_conflict`) with a neutral restart instruction, not the previous request or its tools; weak or unverified command audio after a verified wake degrades to `unenrolled` (`unverified_command`, `RoleUnenrolled`) so non-personal home controls still run without member memory, write authority, or personal follow-up inheritance. Cancel, disconnect, a new wake and lease expiry bound evidence lifetime.
- **Persistent helper & two-stage wake verification (`wake_verify`)**: `voiceprint.adapter: "onnx_cmd"` supports one-shot execution and a persistent NDJSON worker (`--daemon`, handling `ping`, `embed`, and optional SenseVoice `transcribe` when configured with `--asr-model`, `--asr-tokens`, `--asr-sha256`, optional `--asr-lang`, and `--asr-threads`). Embedding signal detection applies an adaptive far-field frame threshold (`strongFrameStd=0.005`, `quietFrameStdFloor=0.0015`, `quietSpeechOverNoise=2.5`, `minActiveFrames=15`). When `hub.yaml` enables `wake_verify` (`enabled`, `model_version`, `accepted_patterns`, `timeout_ms`, `require_when_media_playing`), `candidate` detections wait through a 240 ms holdoff before claiming (promoted or superseded if a `confident` detection arrives), show a soft breathing ice-cyan LED state (`assist_phase=5`) with no audio feedback until `wake_grant`, and fail closed (`wake_yield`: `stage2_rejected` / `stage2_error` / `missing_probe` / `invalid_probe`). `confident` claims are sent lightweight without an inline probe and bypass Stage 2 unless `require_when_media_playing` is enabled and a node's `ambient_media_entities` is actively playing (unmuted, non-zero volume, with no `ambient_media_inactive_switches` `on`), in which case the hub replies `wake_need_probe` (with `claim_id` when nonzero) and the node replies with its frozen probe (`pcm16_b64`) or `probe_unavailable: true`—failing open (`stage2_fail_open`) on missing/unavailable probe or transcriber error.
- **Enrollment and activation**: the existing roster is authoritative after first seeding. Profile, phone, presence, pacing and voiceprint changes take effect on subsequent resolutions. Enroll explicitly, never from a collector event or a wake training label. Helpers operate locally, with threshold and runner-up checks on model-specific embeddings. Neither a model update nor a role hint can migrate voiceprints between versions.
- **No room-derived or self-claimed authority**:
  - `NodeProfile` supplies ONLY privacy ceilings (`PrivacyLevel`) and default UX pacing when the speaker is unknown—never elevated authority.
  - `IdentityIdentified` requires a verified signal: Phase 1 authenticated `HAUserID` mapped to a `Member`, or Phase 2 voiceprint match with `Confidence >= threshold` and clear margin over the runner-up.
  - Unrecognized voices (`IdentityUnenrolled`), borderline voiceprint matches (`IdentityAmbiguous`), and **unverified verbal self-claims** ("I'm Dad" without verification) ALL keep `ToolRole = RoleUnenrolled` regardless of room (never substituted with `RoleChild` or any other role). Room privacy restrictions are applied strictly by **intersection** inside `haguard` (so an `Unenrolled` voice in a `PrivacyChild` room remains able to wake and converse safely while receiving an empty actuation set), with `AllowPrivateMemory = false` and empty `WriteAuthority.AllowedWriteScopes` (no durable writes or curation).
- **Privacy ceiling**: `AllowPrivateMemory` is `true` if and only if `Kind == IdentityIdentified` AND `node.PrivacyLevel == PrivacyPrivate`. Inside `PrivacyPublic` or `PrivacyChild` rooms, even an `Identified` adult receives `AllowPrivateMemory = false` (only `normal`-sensitivity rows load).
- **Extensible roster**: Members live in SQLite (`members` table); adding adults, seniors, or children requires zero code or schema changes.

### 3.3 `internal/memory` — Scoped Knowledge, Sensitivity Enforcement & Async Curator

```go
type MemoryPacket struct {
    RoomFacts      []string
    HouseholdFacts []string
    MemberFacts    []string // empty unless Authorized; private rows excluded when AllowPrivateMemory == false
    RecentTurns    []SessionTurn
}

type MemoryWrite struct {
    Scope       domain.MemoryScope // room | household | member
    OwnerID     string
    Sensitivity domain.Sensitivity // normal | private
    Content     string
    Tags        string
}

type Store interface {
    Assemble(ctx context.Context, node domain.NodeProfile, speaker domain.SpeakerContext, hubConversationID string, query string) (MemoryPacket, error)
    CommitExplicit(ctx context.Context, auth domain.WriteAuthority, req MemoryWrite) (int64, error)
    Forget(ctx context.Context, auth domain.WriteAuthority, query string) (int, error)
    AppendSessionTurn(ctx context.Context, turn SessionTurn) error
    EnqueueCuration(turn CompletedTurn) // non-blocking; ignored when turn.WriteAuthority.AllowedWriteScopes is empty
}
```

**Invariants**:
- **Per-row SQL privacy, member ownership & sensitivity enforcement**:
  - Every `memories` read query filters strictly on `(scope, scope_owner_id)` ∈ `speaker.Policy.AllowedReadScopes`, `active = 1`, AND `sensitivity = 'normal'` whenever `speaker.Policy.AllowPrivateMemory == false` (`sensitivity IN ('normal', 'private')` only when `AllowPrivateMemory == true`).
  - Every `session_turns` replay query filters strictly on `hub_conversation_id = ?`, **member ownership** (`member_id IS NULL OR member_id = ?` for `Identified` speakers; `member_id IS NULL` for `Unenrolled`/`Ambiguous`), AND `sensitivity = 'normal'` whenever the destination turn has `AllowPrivateMemory == false`.
  - Each turn's stored `sensitivity` is **explicitly computed** before persistence—never left to a default column value. A turn is classified `private` if **any** of the following occurred: (a) any `private` memory row was read during `Assemble`, (b) any tool executed during the turn returned `TouchedPrivate == true` (covering both reading private tool data **and** writing/deleting a `private` memory such as "remember this privately"), or (c) the user input explicitly requested private handling. Otherwise the turn is `normal`.
  - Cross-room session handoff is allowed **only** for an `Identified` member explicitly referencing their own recent `member_id`-owned conversation within the sliding window (`10 min`), filtered by `sensitivity = 'normal'` if the destination room is `public` or `child`.
- **Server-derived write & delete authorization**:
  - `CommitExplicit` verifies `(req.Scope, req.OwnerID)` ∈ `auth.AllowedWriteScopes` and `req.Sensitivity != SensitivityPrivate || auth.AllowPrivateWrite`; unauthorized requests fail closed.
  - `Forget` constrains soft-deletion (`UPDATE memories SET active = 0`) strictly to rows matching `auth.AllowedWriteScopes` (and `sensitivity = 'normal'` unless `auth.AllowPrivateWrite`). `Unenrolled` speakers have empty `AllowedWriteScopes` and cannot mutate or erase `Household` or `Member` memories.
- **Poisoning-resistant async curation**:
  - `CompletedTurn` carries the turn's server-derived `WriteAuthority`. Model-extracted candidate facts are treated strictly as untrusted data: curation cannot choose an arbitrary owner or promote an utterance to `Household` scope outside `auth.AllowedWriteScopes`.
  - Duplicate lookup and `supersedes_id` resolution enforce `WHERE scope = ? AND scope_owner_id = ? AND active = 1` **plus** `AND sensitivity = 'normal'` whenever `auth.AllowPrivateWrite == false` (so a public-room turn can never read, match, or replace a member's `private` row). Superseding an existing row additionally requires `auth.CanSupersede == true`; otherwise curation may only insert non-superseding facts or skip duplicates.
  - Runs on a bounded worker queue (`cap = 64`) after eligible turn acknowledgement with zero added voice latency.
- **Bounded token budget**: Default ceilings (`Room <= 600`, `Household <= 800`, `Member <= 600`, `Session <= 1200` tokens).
- **Same-node re-wake**: a configured short window can recover only `normal` turns with the exact verified Member owner. Two guests are not the same person merely because their database `member_id` is NULL.

### 3.4 `internal/scheduler` — Timers, Recurring Reminders & Event Announcements

```go
type ScheduleKind string

const (
    ScheduleOneShot ScheduleKind = "one_shot"
    ScheduleCron    ScheduleKind = "cron"
    ScheduleHAEvent ScheduleKind = "ha_event"
    ScheduleMemberReturn ScheduleKind = "member_return"
)

type ScheduleSpec struct {
    Kind      ScheduleKind
    Title     string
    Message   string
    TriggerAt *time.Time        // one_shot
    CronExpr  string            // 5-field cron in household IANA timezone
    EventRule *EventRule        // ha_event
    Target    domain.TargetSpec
    CreatedBy string            // member_id or "system"
}

type Engine interface {
    Create(ctx context.Context, spec ScheduleSpec) (int64, error)
    Cancel(ctx context.Context, filter CancelFilter) (int, error)
    List(ctx context.Context, filter ListFilter) ([]ScheduleRecord, error)
    Run(ctx context.Context) error
}
```

**Invariants**:
- Schedules persist in SQLite before spoken confirmation.
- The hub binds a personal reminder's creator and recipient before persistence. An explicit recipient must be authorized by the request itself; phone names and service IDs are not model inputs. `member_phone` delivers only to that active Member's unique registered mobile app. `member_return` is a one-shot personal arrival, not an arbitrary subscription chosen by a model. A phone delivery failure must never fall back to a room announcement.
- A verified personal reminder request that ends in a clarifying question without tool execution may authorize a time-only answer through one matching follow-up slot. Neither a fresh wake, a different speaker nor text recalled from memory conveys that permission. The general management schedule listing excludes private targets.
- After HAOS reboot, missed `one_shot` timers within `5 min` fire with a brief late prefix; older expired timers transition to `missed` rather than firing stale alarms overnight.
- Quiet-hour policy routes `normal` priority announcements to attenuated volume or morning deferral; `urgent` announcements deliver immediately.

### 3.5 `internal/brain` — Stateless Responses API Turn Engine & Placeholder Gate

```go
type TurnEventKind string

const (
    EventPlaceholder          TurnEventKind = "placeholder"
    EventTextClause           TurnEventKind = "text_clause"
    EventToolStarted          TurnEventKind = "tool_started"
    EventContinueConversation TurnEventKind = "continue_conversation"
    EventGenerationDone       TurnEventKind = "generation_done"
    EventError                TurnEventKind = "error"
)

type TurnEvent struct {
    Kind           TurnEventKind
    PlaceholderKey string // e.g., "checking_info", "checking_device", "thinking"
    Text           string // clause-delimited text ready for TTS
    ToolName       string
    Continue       bool
    Audit          *TurnAudit
    Err            error
}

type GenerationStatus string

const (
    GenInProgress GenerationStatus = "in_progress"
    GenSucceeded  GenerationStatus = "succeeded"
    GenCancelled  GenerationStatus = "cancelled"
    GenFailed     GenerationStatus = "failed"
)

type PlaybackStatus string

const (
    PlaybackUnobserved         PlaybackStatus = "unobserved"
    PlaybackConfirmedCompleted PlaybackStatus = "confirmed_completed"
    PlaybackCancelled          PlaybackStatus = "cancelled"
    PlaybackFailed             PlaybackStatus = "failed"
)

type PlaybackOutcome struct {
    Status PlaybackStatus
    Err    error
}

type TurnInput struct {
    TurnID               string
    HubConversationID    string // hub-allocated ULID; reused ONLY when ContinuationVerified == true and pendingFollowUp matches
    HAConversationID     string // optional external HA correlation ID (never used alone as satellite session key)
    ContinuationVerified bool   // true ONLY when the run initiator explicitly proves this turn is a follow-up (never timing-guessed)
    TurnIndex            int    // 0 on fresh wake or principal fork; incremented per verified follow-up within HubConversationID
    LeaseID              string // active Wake Arbitration lease (fences stale playback in Phase 2)
    Node                 domain.NodeProfile
    Speaker              domain.SpeakerContext
    Transcript           string
    ReceivedAt           time.Time
}

type Engine interface {
    RunTurn(ctx context.Context, in TurnInput) <-chan TurnEvent
    AcknowledgePlayback(turnID string, outcome PlaybackOutcome)
}
```

**Invariants**:
- **Hub-owned conversation isolation (explicit initiator proof; zero timing heuristics)**: HA's `AssistSatelliteEntity` and stock ESPHome both reuse `conversation_id` across fresh wakes until timeout, and stock ESPHome's local `Key1` cancel (`request_stop()`) returns to `idle` without notifying HA—making any entity-state timing heuristic vulnerable to a cancel-then-quick-wake hijack between two `Unenrolled` speakers. Therefore, the hub owns `HubConversationID` and arms a single-use `pendingFollowUp` slot—keyed by `node_id` for `direct_ws` satellites and by `(HAUserID, ExpectedHAConversationID)` for authenticated HA UI chats—storing `(HubConversationID, ExpectedHAConversationID, ExpectedPrincipal, ExpiresAt)` only when the transport supports verified continuation and a turn emits `EventContinueConversation(true)`. An incoming turn reuses `HubConversationID` **if and only if** all four hold (consuming **only** the matched slot atomically, leaving unrelated chat slots intact):
  1. **Explicit initiator continuation marker (`ContinuationVerified == true`)**:
     - **Phase 2 (`direct_ws`)**: The ESP32-S3 node emits explicit protocol opcodes (`FollowUpStart` carrying `HubConversationID` vs. `WakeClaim`, which unconditionally clears that node's `pendingFollowUp` and starts a fresh `HubConversationID`). Only `FollowUpStart` matching the node's armed `HubConversationID` sets `ContinuationVerified = true`.
     - **Phase 1 authenticated HA clients (`ha_bridge`, `HAUserID` present)**: Authenticated Companion App / web UI chats set `ContinuationVerified = true` and look up the slot strictly by exact `(HAUserID, HAConversationID == ExpectedHAConversationID)` match; starting a separate chat B allocates a fresh `HubConversationID` and leaves chat A's slot untouched.
     - **Phase 1 unmodified stock ESPHome satellites (`ha_bridge`, zero firmware changes)**: Because stock ESPHome exposes no run-initiator continuation marker to HA, `ha_bridge` sets `ContinuationVerified = false` and never relies on entity-state timing heuristics; every stock-satellite turn starts a fresh `HubConversationID` (`TurnIndex = 0`), and `ha_bridge` does not emit `continue_conversation = true` on unmodified stock satellites. Deterministic continuous satellite dialogue activates on Phase 2 `direct_ws` (or firmware emitting an explicit initiator marker).
  2. **Slot correlation match**: Incoming `HubConversationID` (Phase 2 `FollowUpStart`) or `(HAUserID, HAConversationID)` (Phase 1 authenticated UI) matches the armed slot's expected identifier **before** consuming it.
  3. **Principal match**: The re-resolved speaker (`Kind`, `MemberID`) matches `ExpectedPrincipal` (any change—such as Member B answering Member A's follow-up—forks to a new `HubConversationID`).
  4. **Unexpired window**: `ReceivedAt <= ExpiresAt`.
- **Stateless multi-round Responses API tool replay (`store: false`)**:
  - Each turn maintains an in-memory `workingInput []ResponseItem` initialized with assembled session turns plus the latest timestamped user message (`[YYYY-MM-DD HH:MM:SS Weekday] ...`).
  - When a round emits tool calls (`response.output_item.done` / `response.function_call_arguments.done` through `response.completed`), `brain` appends the round's returned assistant `output` items **verbatim**—preserving every `reasoning` item (including opaque/encrypted content) and every `function_call` item—executes all calls in the round (supporting parallel multi-call rounds, e.g., 2+ calls in one round), and appends one `function_call_output` item per `call_id` before re-submitting `POST /v1/responses`.
  - Static household + role instructions sit at the front of `instructions` so upstream prefix caches remain maximally reusable.
- **Synchronous audit + explicit generation vs. playback completion**:
  - `turn_audit` is inserted at **turn start** (`generation_status = 'in_progress'`). Every `haguard` / tool decision is persisted synchronously to `tool_audit` at guard execution time—before HA actuation finishes or cancellation can interrupt generation—so an accepted HA action is never lost from the audit trail.
  - `EventGenerationDone` finalizes `generation_status` (`succeeded`, `cancelled`, or `failed`), and `Transport` later calls `AcknowledgePlayback(turnID, outcome)` to record `playback_status`.
  - **Curation gate**:
    - **Phase 1 (`ha_bridge`)**: HA's `ConversationEntity` receives no post-TTS playback callback; `ha_bridge` reports `PlaybackUnobserved` when the SSE stream completes cleanly without `EventError` or `ctx` cancel (and `PlaybackCancelled` / `PlaybackFailed` otherwise). Curation runs **only** when `generation_status == 'succeeded'` AND `playback_status == 'unobserved'`.
    - **Phase 2 (`direct_ws`)**: Transport owns playback and reports `PlaybackConfirmedCompleted`, `PlaybackCancelled`, or `PlaybackFailed`. Curation runs **only** when `generation_status == 'succeeded'` AND `playback_status == 'confirmed_completed'`.
- **Latency-Class Tool Feedback & Placeholder Suppression**: Tool definitions declare `LatencyClass` (`fast`, `normal`, `slow`). `fast` HA/memory/schedule mutations omit spoken bridges; `normal` read tools (`ha_get_state`, `schedule_list`) honor `speech.placeholder.grace_ms` (default `400 ms`); `slow` MCP tools emit their placeholder immediately; independently, a unified `direct_ws` `thinking_pulse` timer fires at `4 s` and repeats every `6 s` across slow LLM thinking and tool execution until the first reply clause is ready (or the turn closes silently). Once `EventTextClause` arrives, `brain` and `direct_ws` suppress queued or late placeholders, and the ESP32 node discards unstarted queued placeholder chunks when real TTS `audio_frame`s arrive. If a turn fails during `PROCESSING` before any audio has played, the node plays its local Flash `turn_error` earcon.
- **Bounded follow-ups & tool rounds**: Hard ceilings on tool rounds per turn (default `4`) and follow-up turns per `HubConversationID` (`speaker.Policy.MaxFollowUpTurns`, default `4–6`).

### 3.6 `internal/tools` — Declarative HA Safety Guards (`haguard`), Built-ins & MCP

```go
type ToolDef struct {
    Name         string
    Description  string
    Parameters   json.RawMessage // strict JSON Schema object
    Placeholder  string          // default placeholder key for normal/slow tools
    LatencyClass string          // "fast" | "normal" | "slow"
}

type ToolCall struct {
    CallID    string
    Name      string
    Arguments json.RawMessage
}

type ToolResult struct {
    CallID         string
    Output         string
    IsError        bool
    Denied         bool   // true when blocked by haguard or role policy
    TouchedPrivate bool   // true if the tool read, wrote, or deleted private data (marks turn sensitivity = 'private')
    RuleID         string // audit trail for guard decisions
}

type Registry interface {
    Definitions(node domain.NodeProfile, policy domain.Policy) []ToolDef
    Execute(ctx context.Context, node domain.NodeProfile, speaker domain.SpeakerContext, call ToolCall) ToolResult
}
```

---

## 4. The Four Real Seams

| Seam | Purpose | Concrete Adapters |
|---|---|---|
| **`Transport`** (`internal/transport`) | Bridges audio/text turns between physical **Nodes** and the Go hub | 1. `ha_bridge` (Phase 1: HTTP/SSE from thin HACS integration, zero firmware changes)<br>2. `direct_ws` (Phase 2: LAN WebSocket from ESP32-S3 nodes for pre-chime SNR arbitration, raw audio voiceprint, and direct cached WAV playback) |
| **`LLM`** (`internal/llm`) | Streams Responses API text deltas, reasoning items, and tool calls | 1. `responses` (`POST /v1/responses` SSE client, configurable base URL/model)<br>2. `fake` (deterministic scripted SSE replay for offline E2E tests, including multi-call & reasoning rounds) |
| **`Speech`** (`internal/speech`) | Transcribes/synthesizes speech and serves cached **Placeholders** | 1. `mimo` (Phase 1 MiMo STT/TTS + local pre-synthesized 16 kHz WAV placeholder cache)<br>2. `streaming_ws` (Phase 2 cloud WebSocket streaming ASR/TTS) + `fake` for tests |
| **`HomeBus`** (`internal/homebus`) | Reads HA state/areas/occupancy, invokes guarded services, fires announcements | 1. `supervisor` (`http://supervisor/core/api` + WS state mirror)<br>2. `memhome` (in-memory fake HA world for offline E2E guard, presence & routing tests) |

---

## 5. Voice Turn Execution, Assist Speech Wiring & Cached Placeholder UX

```mermaid
sequenceDiagram
    participant N as Winning Node
    participant T as Transport + Speech (STT/TTS)
    participant B as brain (Responses API)
    participant G as tools (haguard / MCP)

    N->>T: Post-wake speech -> MiMo STT (via HACS STT / hub Speech seam)
    T->>B: RunTurn(ctx, TurnInput{HubConversationID, HAConversationID(corr), TurnIndex, ...})
    B->>B: Assemble L0-L3 memory (SQL scope + sensitivity filter)
    B->>B: POST /v1/responses (stream=true, store=false)

    alt Fast Path (direct reply or HA light toggle < 400ms)
        B-->>T: EventTextClause("好的，已关闭书房主灯。")
        T-->>N: Play clause via MiMo TTS
    else Deep Path (web search / multi-step tool >= 400ms)
        B->>G: Execute(tool_call[1..K]) + start 400ms timer
        Note over B,T: At t=400ms, tool still running
        B-->>T: EventPlaceholder("checking_info")
        T-->>N: Play cached MiMo WAV ("好的，我查一下。")
        G-->>B: ToolResult[1..K]
        B->>B: POST /v1/responses (verbatim reasoning+function_call + function_call_output[1..K])
        B-->>T: EventTextClause(clause 1..N)
        T-->>N: Stream clause TTS after placeholder
    end

    B-->>T: EventContinueConversation(bool) + EventGenerationDone
    T->>B: AcknowledgePlayback(turnID, PlaybackOutcome)
    B-)B: memory.EnqueueCuration(turn) [async, authorized scopes only]
```

### Phase 1 Assist Speech Wiring & Streaming Reality
- **Full Assist speech wiring**: `custom_components/ha_family_agent/` registers three thin HA platforms backed by the Go hub:
  1. `conversation.py` (`ConversationEntity`, `supports_streaming = True`, feeding `ChatLog.async_add_delta_content_stream`).
  2. `stt.py` (`SpeechToTextEntity`, forwarding microphone audio to the hub's `Speech` seam—MiMo in Phase 1, streaming WS ASR in Phase 2).
  3. `tts.py` (`TextToSpeechEntity`, streaming-input capable wrapper around the hub's `Speech` seam—returning locally pre-synthesized 16 kHz MiMo WAV bytes on exact cached **Placeholder** phrase hits and forwarding normal clauses to MiMo TTS).
- **HA Assist streaming caveat & live measurement gate**: On HA Core `2026.1+`, Assist's `pipeline.py` begins early TTS playback only when the TTS entity accepts streaming input AND HA's stream-start threshold is satisfied. A short placeholder emitted after a tool begins does not automatically trigger immediate playback if HA buffers short text deltas. Therefore, **Phase 1 acceptance is gated on measured over-the-air satellite time-to-first-audio (TTFA) for a simulated 2.5 s slow tool**, not local cache lookup time. If HA's pipeline delays short mid-turn placeholders, Phase 1 documents that exact measured floor cleanly while **Phase 2 (`direct_ws`)** drives speaker audio frames directly with deterministic `< 50 ms` placeholder start.
- **Hardware half-duplex, `CLAIMING` pre-buffer & continuous-dialogue boundary**: Existing single-I2S ESP32-S3 firmware operates half-duplex with a 450 ms wake re-arm guard, a 120 ms post-playback follow-up settle that discards the leading 80 ms (`2560` bytes of 16 kHz mono PCM16) to drop I2S/codec startup transients, and hardware `Key1` cancel. During `CLAIMING`, `direct_ws` nodes buffer up to 1.0 s (32 KB) of audio in PSRAM (showing a soft breathing ice-cyan ring at `assist_phase=5` for candidate verification, then a brighter sky-blue ring with a 2-LED white-cyan comet at `assist_phase=2` while listening) and replay it into WebSocket capture and `command_vad` (`700/960 ms` normal wake pause, `1000/1300 ms` gentle with `1600 ms` `min_end_silence`) on `wake_grant`, discarding it on `wake_yield`/cancel so neither arbitration nor Stage 2 verification clips initial syllables. On `WAKE_ONLY`, the node queues Flash `wake_ack` immediately and sets `local_ack_played: true` in `audio_end` so the hub returns `turn_done` (`continue_conversation: true`) without repeating `local_cue("wake_ack")`. Because unmodified stock ESPHome does not signal follow-up vs. fresh-wake origin to HA, Phase 1 keeps stock satellites strictly single-turn isolated (`HubConversationID` per turn) while authenticated HA UI clients support multi-turn follow-ups; deterministic continuous satellite dialogue (`FollowUpStart` vs. `WakeClaim`) lands in Phase 2 `direct_ws`, and voice barge-in during playback is deferred to an optional Phase 3 dual-I2S/AEC branch.

---

## 6. Declarative HA Safety Guard Engine (`tools/haguard`) & Pipeline Integrity

### Preventing Native HA Assist Bypass (Critical Invariant)
Selecting `ha_family_agent` as a pipeline's conversation agent is **not** sufficient on its own: HA Core's Assist dispatcher evaluates **sentence-trigger automations** first and, when enabled, **local intent handlers** (`prefer_local_intents`) before invoking the conversation entity—allowing a matching command to bypass `haguard` and audit logging completely.

Required deployment invariants:
1. Every Assist pipeline bound to `ha_family_agent` **must** set `prefer_local_intents: false` (the serialized HA Core Assist pipeline key).
2. Do not register sentence-trigger automations for guarded domains/entities; keep denied domains (`lock`, `cover`, `camera`, `alarm_control_panel`) unexposed in HA's Assist Expose Entities registry as defense-in-depth.
3. `custom_components/ha_family_agent` and the Ingress health panel actively inspect `prefer_local_intents` and exposed entity domains on the bound Assist pipeline at startup and surface a visible warning whenever an unsafe configuration is detected.
4. **Phase 1 release gate**:
   - Positive safety test: execute a denied command end-to-end on a live satellite and verify `haguard` blocks it (`Denied: true`, `tool_audit` + `turn_audit` written, zero HA state mutation).
   - Negative control: enable `prefer_local_intents: true` on a test pipeline and verify the startup/Ingress health check detects and flags the unsafe configuration.

### Six-Stage Fail-Closed Evaluation Pipeline (`ha-policy.yaml`)
1. **Structural validation**: Reject empty targets, `entity_id: all`, and unapproved `area_id`/`device_id` wildcards.
2. **Global domain deny**: Reject any domain in `denied_domains` (built-in floor: `lock`, `cover`, `camera`, `alarm_control_panel`, `hassio`, `update`).
3. **Role & room-privacy intersection (fail-closed for restricted roles)**:
   - **Unrestricted household roles (`adult`, `senior`)**: an absent `role_overrides[role]` inherits the full global `domain_rules` (still bounded by `denied_domains`, exposure, parameter invariants, and `approved_scripts`); if explicitly configured, it narrows via intersection.
   - **Restricted roles (`child`, `unenrolled`)**: an absent `role_overrides[role]` fails closed to an **empty actuation permission set** (never inheriting global `domain_rules`; open wake and conversation remain unaffected). When present, `effective_services = domain_rules[domain].allowed_services ∩ role_overrides[role].allowed_services`.
   - Enforce `role_overrides[role].allowed_room_privacy` against `node.PrivacyLevel` and `scope: "current_room_only"` against `node.HAAreaID`. Room restrictions always **intersect** with `ToolRole`—never substitute one role for another.
4. **Exposure, entity & room/node location scoping**: Confirm every target entity is explicitly allowlisted/exposed; resolve relative room requests ("turn off the lights") to `node.HAAreaID` first; enforce optional `scope: "current_room_only"`, `allowed_rooms`, and `allowed_nodes` constraints configured on `domain_rules`, per-entity `entity_rules`, and `approved_scripts` fail-closed (both in `haguard` enforcement and in per-node prompt/tool visibility, so unlocated UI clients and satellites in other rooms cannot view or actuate room-locked devices).
5. **Domain & entity parameter invariants**: Enforce `required_params` (e.g., `light.*` requires `transition: 0.5`) and numeric/enum bounds (`brightness_pct: 0..100`, plus per-entity `entity_rules.<id>.param_bounds`).
6. **Approved custom script allowlist**: Sensitive actuators (such as interlocked window/curtain movements or room-scoped TV/bed scripts) are exposed solely via `approved_scripts`, optionally scoped via `allowed_rooms` / `allowed_nodes`. At policy load time, `haguard` compiles each script's `parameters` as a **strict JSON Schema object** (`type: "object"`, explicit `properties`, `required`, and `additionalProperties: false`); malformed script schemas fail hub startup.
Every evaluation—allowed or denied—is persisted synchronously to `tool_audit` with its `rule_id` and decision before HA execution returns or generation completes.

---

## 7. SQLite Schema (WAL + FTS5)

Single runtime database at `/data/family_agent.db`, opened with:
`PRAGMA journal_mode=WAL; PRAGMA synchronous=NORMAL; PRAGMA foreign_keys=ON; PRAGMA busy_timeout=5000;`

```sql
CREATE TABLE acoustic_groups (
    group_id           TEXT PRIMARY KEY,
    election_window_ms INTEGER NOT NULL DEFAULT 150,
    cooldown_ms        INTEGER NOT NULL DEFAULT 500,
    lease_ttl_seconds  INTEGER NOT NULL DEFAULT 30
);

CREATE TABLE nodes (
    node_id                TEXT PRIMARY KEY,
    room_id                TEXT NOT NULL,
    ha_area_id             TEXT NOT NULL,
    acoustic_group_id      TEXT NOT NULL REFERENCES acoustic_groups(group_id),
    privacy_level          TEXT NOT NULL CHECK (privacy_level IN ('public', 'private', 'child')),
    default_speech_pace    TEXT NOT NULL DEFAULT 'normal',
    default_vad_silence_ms INTEGER NOT NULL DEFAULT 950,
    quiet_start            TEXT, -- HH:MM local time, nullable
    quiet_end              TEXT, -- HH:MM local time, nullable
    quiet_volume_pct       INTEGER NOT NULL DEFAULT 25,
    occupancy_entity       TEXT, -- anonymous room occupancy (empty-room skip only)
    assist_entity_id       TEXT NOT NULL,
    updated_at             TEXT NOT NULL
);

CREATE TABLE members (
    member_id               TEXT PRIMARY KEY,
    display_name            TEXT NOT NULL,
    role                    TEXT NOT NULL CHECK (role IN ('adult', 'senior', 'child')),
    ha_user_id              TEXT UNIQUE, -- optional mapping for authenticated HA clients
    room_presence_entity    TEXT,        -- optional member-specific room tracker
    fallback_notify_service TEXT,        -- e.g., notify.mobile_app_* when presence unknown
    speech_pace             TEXT NOT NULL DEFAULT 'normal',
    vad_silence_ms          INTEGER NOT NULL DEFAULT 900,
    active                  INTEGER NOT NULL DEFAULT 1,
    created_at              TEXT NOT NULL
);

CREATE TABLE member_voiceprints (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    member_id         TEXT NOT NULL REFERENCES members(member_id) ON DELETE CASCADE,
    model_version     TEXT NOT NULL,
    embedding         BLOB NOT NULL, -- float32 little-endian vector
    source_artifact   TEXT,
    created_at        TEXT NOT NULL
);

CREATE TABLE memories (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    scope             TEXT NOT NULL CHECK (scope IN ('room', 'household', 'member')),
    scope_owner_id    TEXT NOT NULL, -- room_id, 'household', or member_id
    sensitivity       TEXT NOT NULL DEFAULT 'normal' CHECK (sensitivity IN ('normal', 'private')),
    content           TEXT NOT NULL,
    tags              TEXT NOT NULL DEFAULT '',
    confidence        REAL NOT NULL DEFAULT 1.0,
    source_node_id    TEXT,
    source_turn_id    TEXT,
    supersedes_id     INTEGER REFERENCES memories(id),
    active            INTEGER NOT NULL DEFAULT 1,
    created_at        TEXT NOT NULL,
    updated_at        TEXT NOT NULL
);

CREATE INDEX idx_memories_scope_active ON memories(scope, scope_owner_id, active, sensitivity);

CREATE VIRTUAL TABLE memories_fts USING fts5(
    content,
    tags,
    content='memories',
    content_rowid='id',
    tokenize='unicode61'
);

CREATE TRIGGER memories_ai AFTER INSERT ON memories BEGIN
    INSERT INTO memories_fts(rowid, content, tags)
    VALUES (new.id, new.content, new.tags);
END;

CREATE TRIGGER memories_ad AFTER DELETE ON memories BEGIN
    INSERT INTO memories_fts(memories_fts, rowid, content, tags)
    VALUES ('delete', old.id, old.content, old.tags);
END;

CREATE TRIGGER memories_au AFTER UPDATE ON memories BEGIN
    INSERT INTO memories_fts(memories_fts, rowid, content, tags)
    VALUES ('delete', old.id, old.content, old.tags);
    INSERT INTO memories_fts(rowid, content, tags)
    VALUES (new.id, new.content, new.tags);
END;

CREATE TABLE session_turns (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    hub_conversation_id TEXT NOT NULL,
    ha_conversation_id  TEXT, -- optional HA correlation only
    turn_index          INTEGER NOT NULL,
    room_id             TEXT NOT NULL,
    node_id             TEXT NOT NULL,
    speaker_kind        TEXT NOT NULL CHECK (speaker_kind IN ('identified', 'ambiguous', 'unenrolled')),
    member_id           TEXT, -- nullable unless identified
    sensitivity         TEXT NOT NULL CHECK (sensitivity IN ('normal', 'private')), -- computed per turn; no silent default
    user_text           TEXT NOT NULL,
    assistant_text      TEXT NOT NULL,
    created_at          TEXT NOT NULL,
    UNIQUE (hub_conversation_id, turn_index)
);

CREATE INDEX idx_session_turns_conv ON session_turns(hub_conversation_id, turn_index);
CREATE INDEX idx_session_turns_member_time ON session_turns(member_id, created_at DESC);

CREATE TABLE schedules (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    kind              TEXT NOT NULL CHECK (kind IN ('one_shot', 'cron', 'ha_event', 'member_return')),
    title             TEXT NOT NULL,
    message           TEXT NOT NULL,
    trigger_at        TEXT, -- RFC3339 for one_shot
    cron_expr         TEXT, -- 5-field cron for recurring
    event_rule_json   TEXT, -- JSON predicate for ha_event or bound member_return
    target_scope      TEXT NOT NULL CHECK (target_scope IN ('node', 'room', 'household', 'member_presence', 'member_phone')),
    target_id         TEXT NOT NULL,
    priority          TEXT NOT NULL DEFAULT 'normal' CHECK (priority IN ('normal', 'urgent')),
    created_by        TEXT NOT NULL,
    status            TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'fired', 'missed', 'cancelled')),
    next_run_at       TEXT,
    last_run_at       TEXT,
    created_at        TEXT NOT NULL
);

CREATE INDEX idx_schedules_due ON schedules(status, next_run_at);

CREATE TABLE turn_audit (
    turn_id             TEXT PRIMARY KEY,
    hub_conversation_id TEXT NOT NULL,
    ha_conversation_id  TEXT,
    node_id             TEXT NOT NULL,
    room_id             TEXT NOT NULL,
    speaker_kind        TEXT NOT NULL,
    member_id           TEXT,
    transcript          TEXT NOT NULL,
    response_text       TEXT NOT NULL DEFAULT '',
    placeholder_key     TEXT,
    ttfa_ms             INTEGER,
    total_ms            INTEGER,
    generation_status   TEXT NOT NULL CHECK (generation_status IN ('in_progress', 'succeeded', 'cancelled', 'failed')),
    playback_status     TEXT NOT NULL DEFAULT 'unobserved' CHECK (playback_status IN ('unobserved', 'confirmed_completed', 'cancelled', 'failed')),
    error_text          TEXT,
    created_at          TEXT NOT NULL,
    finished_at         TEXT
);

CREATE TABLE tool_audit (
    id                  INTEGER PRIMARY KEY AUTOINCREMENT,
    turn_id             TEXT NOT NULL REFERENCES turn_audit(turn_id) ON DELETE CASCADE,
    call_id             TEXT NOT NULL,
    tool_name           TEXT NOT NULL,
    arguments_json      TEXT NOT NULL,
    allowed             INTEGER NOT NULL CHECK (allowed IN (0, 1)),
    rule_id             TEXT NOT NULL,
    error_text          TEXT,
    created_at          TEXT NOT NULL
);

CREATE INDEX idx_tool_audit_turn ON tool_audit(turn_id, id);
```

*(Retrieval queries MUST join `memories_fts` back to `memories m ON m.id = memories_fts.rowid` with `m.active = 1`, scope/owner predicates, and `m.sensitivity` filtering. For unsegmented Chinese queries, `internal/memory` pairs FTS5 with CJK bigram tokenization at index/query time inside Go, keeping zero external dependencies.)*

---

## 8. Collector Artifact Contract & Wake-Word Toolkit Boundary

### Opt-In Collector (`custom_components/ha_family_agent/collector/`)
Disabled by default; enabled via the HACS integration config flow with selectable storage sink (`local` `/media`, `smb`, or `webdav`). Every artifact follows one uniform layout:

```text
<root>/<node_id>/<YYYY-MM-DD>/
├── <UTC_TS>_<clip_id>_prewake.wav         # 16 kHz mono PCM16 pre-roll uploaded after idle
├── <UTC_TS>_<run_id>_command.wav          # post-wake command audio streamed to ASR
└── <UTC_TS>_<run_id>_interaction.json     # schema_version, node_id, room_id, conversation_id,
                                           # stt_text, speaker_kind, tools, reply, timings_ms, status
```

For `direct_ws`, `collect_direct_turns` is off by default per Node. An enabled HA collector subscribes with the bridge Bearer token to `GET /api/v1/collector/direct`; neither satellite authentication nor Ingress grants access. One live subscriber receives only opted-in Turns granted during that subscription. The hub never spools raw audio to disk. A bounded in-memory queue drops excess Turns instead of blocking playback; disconnects discard queued audio. The stream uses a big-endian uint32 JSON length (0 = heartbeat), up to 256 KiB UTF-8 JSON and `pcm_bytes` raw 16 kHz mono PCM16-LE bytes. The integration writes the WAV before its sidecar. The 2 MiB WAV cap does not limit ASR.

Each submitted Turn uses `run_id = hub_turn_id`. `parent_turn_id` identifies the prompting Turn of a follow-up even when identity checks require a new `hub_conversation_id`. `status` covers the whole Turn; `generation_status` and `playback_status` distinguish a generated answer from confirmed delivery. Tool records carry names, call IDs and allow/error outcomes, not arguments, provider error details or results. Timings are milliseconds: `capture_ms` spans grant to audio submission, `stt_ms` covers recognition, `generation_ms` and `ttfa_ms` come from the brain (including placeholders), `processing_ms` spans recognition through audio delivery, `ack_wait_ms` measures the wait for playback disposition, and `total_ms` spans grant to termination. Stages may overlap or be absent on failure. Wake-only acknowledgements have no command PCM; a cancelled listening window with no submission produces no artifact.

This single artifact contract feeds both:
1. **`wakeword/` retraining & false-alarm analysis** (hard negatives and missed real-room positives), and
2. **Phase 2 member voiceprint enrollment** (approving clean `command.wav` clips via HA Ingress UI).

### Recipe-Driven Wake-Word Toolkit (`wakeword/`)
Standalone `uv` Python project isolated from Go and HA Core:
- Driven exclusively by a user-supplied `recipe.yaml` (target phrase, language, persona matrix covering adult/senior/child voices, phonetic confusables, hardware acoustic profile, and HIL playback driver).
- Enforces strict evaluation discipline: **validation-only threshold calibration** (`q`, `w`), **sealed untouched held-out testing**, and **fail-closed physical HIL benchmark & soak tests** requiring live serial microphone cadence coverage (`>= 80%` valid telemetry, bounded gaps, exact Poisson 95% upper bound on false alarms per hour).

---

## 9. Packaging, Private Overlays & Phased Rollout

### HAOS Add-on Configuration & Release Flow
- **Zero compilation on HAOS**: `family_agent/config.yaml` declares `image: ghcr.io/jackjinke/ha-family-agent-{arch}` matching its `version:` tag so HAOS Supervisor pulls prebuilt multi-arch (`amd64`, `aarch64`) images published by GitHub Actions rather than compiling on-device. Local development deploys use `CGO_ENABLED=0` cross-compilation + fast sideload to HAOS.
- **Supervisor paths**:
  - `/data/options.json` holds Add-on UI options configured in Home Assistant Supervisor (pointing to YAML overlay paths, log level, API key env/secret references).
  - `/data/family_agent.db` and `/data/placeholders/` hold persistent runtime state automatically included in HAOS backups.
  - Dedicated `map: ["addon_config:ro"]` mount (exposing only `/addon_configs/<slug>/` read-only at `/config`, never global HA `config:ro` or unrelated secrets) supplies declarative household YAML overlays (`hub.yaml`, `nodes.yaml`, `members.yaml`, `ha-policy.yaml`).
- **Private Household Overlay**: Personal deployments (e.g., a private `homelab` repo) pin a release tag of `ha-family-agent` and maintain only declarative YAML, per-node ~20-line ESPHome manifests referencing `firmware/boards/...`, private `secrets/`, and private `wakeword/` recipes/audio/weights.

### Phased Rollout & Acceptance Gates

| Phase | Deliverables | Acceptance Gate (Verifiable) |
|---|---|---|
| **Phase 0 (Current)** | Repo foundation, `LICENSE` (Apache-2.0), `AGENTS.md`, `GLOSSARY.md`, `DESIGN.md`, ADRs, neutral example configs, `check-public-hygiene.sh`, CI skeleton | Independent `reviewer` sign-off; `./scripts/check-public-hygiene.sh` passes (including negative leak fixtures); SQLite DDL passes insert/update/soft-delete/delete/FTS5 verification |
| **Phase 1: Hub Core + HA Bridge** | Go Add-on (`domain` + 6 deep modules, SQLite WAL, stateless Responses API SSE with multi-call/reasoning replay, MiMo + cached placeholders, `haguard`, scheduler, Ingress UI) + HACS `ha_family_agent` (`conversation`, `stt`, `tts`) | Offline E2E `go test -race ./...` covers: `haguard` fail-closed + allowed `senior` command + denied `unenrolled` command + missing restricted-override empty set + strict JSON Schema scripts, `child`/`unenrolled` service+room intersection, per-row + session owner & `sensitivity` isolation, private-memory write followed by public-room handoff (no leak), initiator-verified follow-up binding & principal-change conversation forking, server-derived memory write/forget/curation bounds, 2-call + reasoning Responses replay, synchronous `tool_audit` on mid-turn cancel, lease liveness during silent tools & transitive wake arbitration, and schedules. Live HAOS verification confirms: denied command intercepted on real satellite, enabled `prefer_local_intents: true` negative control detected by health check, `tool_audit`/`turn_audit` logged, unmodified satellite negative control (prior turn -> cancel -> fresh wake within 3 s yields a new `HubConversationID`), authenticated HA UI follow-up retains context, and measured over-the-air TTFA on a 2.5 s slow tool |
| **Phase 2: Multi-Node Proximity + Firmware/Collector/Wakeword Migration** | Migrate & generalize `firmware/` (`wake_audio_upload` + `proximity_wake`), `collector/`, and `wakeword/` toolkit; add `direct_ws` transport seam, streaming WS speech adapter, and optional CPU ONNX voiceprint inside `identity` | Multi-node living-room proximity arbitration elects single winner with zero double-reply and lease expiry on crash; queued stale-generation audio frame is discarded at playback after a new winner is elected; live `direct_ws` satellite verifies both positive follow-up (`FollowUpStart` retains context) and negative control (request follow-up -> `Key1` cancel before `listening` -> fresh wake within 3 s sends `WakeClaim` and yields a new `HubConversationID`); unenrolled voice wakes safely; voiceprint isolates `Member` memory & confirmed-playback curation; CI passes Go + Python + hygiene checks |
| **Phase 3: Hardening & Optional Full-Duplex** | Cross-room `Identified` session handoff, HA event-triggered proactive briefings, optional dual-I2S/AEC barge-in exploration for supported hardware | End-to-end household soak across multiple rooms & member roles |
