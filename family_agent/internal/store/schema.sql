CREATE TABLE IF NOT EXISTS acoustic_groups (
    group_id           TEXT PRIMARY KEY,
    election_window_ms INTEGER NOT NULL DEFAULT 150,
    cooldown_ms        INTEGER NOT NULL DEFAULT 500,
    lease_ttl_seconds  INTEGER NOT NULL DEFAULT 30
);

CREATE TABLE IF NOT EXISTS nodes (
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
    updated_at             TEXT NOT NULL

);

CREATE TABLE IF NOT EXISTS members (
    member_id               TEXT PRIMARY KEY,
    display_name            TEXT NOT NULL,
    role                    TEXT NOT NULL CHECK (role IN ('adult', 'senior', 'child')),
    ha_user_id              TEXT UNIQUE, -- optional mapping for authenticated HA clients
    room_presence_entity    TEXT,        -- optional member-specific room tracker
    fallback_notify_service TEXT,        -- e.g., notify.mobile_app_* when presence unknown
    speech_pace             TEXT NOT NULL DEFAULT 'normal',
    vad_silence_ms          INTEGER NOT NULL DEFAULT 900,
    memory_profile          INTEGER NOT NULL DEFAULT 1,
    active                  INTEGER NOT NULL DEFAULT 1,
    created_at              TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS member_voiceprints (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    member_id         TEXT NOT NULL REFERENCES members(member_id) ON DELETE CASCADE,
    model_version     TEXT NOT NULL,
    embedding         BLOB NOT NULL, -- float32 little-endian vector
    source_artifact   TEXT,
    created_at        TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS memories (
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

CREATE INDEX IF NOT EXISTS idx_memories_scope_active ON memories(scope, scope_owner_id, active, sensitivity);

CREATE VIRTUAL TABLE IF NOT EXISTS memories_fts USING fts5(
    content,
    tags,
    content='memories',
    content_rowid='id',
    tokenize='unicode61'
);

CREATE TRIGGER IF NOT EXISTS memories_ai AFTER INSERT ON memories BEGIN
    INSERT INTO memories_fts(rowid, content, tags)
    VALUES (new.id, new.content, new.tags);
END;

CREATE TRIGGER IF NOT EXISTS memories_ad AFTER DELETE ON memories BEGIN
    INSERT INTO memories_fts(memories_fts, rowid, content, tags)
    VALUES ('delete', old.id, old.content, old.tags);
END;

CREATE TRIGGER IF NOT EXISTS memories_au AFTER UPDATE ON memories BEGIN
    INSERT INTO memories_fts(memories_fts, rowid, content, tags)
    VALUES ('delete', old.id, old.content, old.tags);
    INSERT INTO memories_fts(rowid, content, tags)
    VALUES (new.id, new.content, new.tags);
END;

CREATE TABLE IF NOT EXISTS session_turns (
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

CREATE INDEX IF NOT EXISTS idx_session_turns_conv ON session_turns(hub_conversation_id, turn_index);
CREATE INDEX IF NOT EXISTS idx_session_turns_member_time ON session_turns(member_id, created_at DESC);

CREATE TABLE IF NOT EXISTS schedules (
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

CREATE INDEX IF NOT EXISTS idx_schedules_due ON schedules(status, next_run_at);

CREATE TABLE IF NOT EXISTS turn_audit (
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

CREATE TABLE IF NOT EXISTS tool_audit (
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

CREATE INDEX IF NOT EXISTS idx_tool_audit_turn ON tool_audit(turn_id, id);

CREATE TABLE IF NOT EXISTS mcp_servers (
    name         TEXT PRIMARY KEY,
    transport    TEXT NOT NULL DEFAULT 'http',
    url          TEXT NOT NULL,
    bearer_token TEXT NOT NULL DEFAULT '',
    optional     INTEGER NOT NULL DEFAULT 1,
    updated_at   TEXT NOT NULL
);
