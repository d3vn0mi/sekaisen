-- The first schema for SQLite 3.
-- No table has a foreign key: engines sharing one file must not serialise
-- their inserts on a parent row.
-- Caller-supplied text and JSON columns use BLOB so NUL bytes, WTF-8 lone
-- surrogates, whitespace, key order and duplicate keys round-trip byte for byte.
-- Engine-owned identifiers use TEXT (default BINARY collation compares by bytes).
-- Timestamps use INTEGER UTC Unix milliseconds (zero time.Time maps to NULL).

CREATE TABLE meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

CREATE TABLE definitions (
    pipeline_id TEXT    NOT NULL,
    hash        TEXT    NOT NULL,
    version     INTEGER NOT NULL,
    source      BLOB    NOT NULL,
    loaded_at   INTEGER NOT NULL,
    PRIMARY KEY (pipeline_id, hash)
);

CREATE TABLE briefs (
    pipeline_id TEXT NOT NULL,
    hash        TEXT NOT NULL,
    name        BLOB NOT NULL,
    bytes       BLOB NOT NULL,
    PRIMARY KEY (pipeline_id, hash, name)
);

CREATE TABLE runs (
    id            TEXT    PRIMARY KEY,
    pipeline_id   TEXT    NOT NULL,
    def_hash      TEXT    NOT NULL,
    inputs        BLOB,
    status        TEXT    NOT NULL,
    current_stage TEXT,
    priority      INTEGER NOT NULL,
    created_at    INTEGER NOT NULL,
    updated_at    INTEGER NOT NULL,
    ended_at      INTEGER,
    version       INTEGER NOT NULL
);

CREATE INDEX runs_queue ON runs (priority DESC, created_at, id);
CREATE INDEX runs_recent ON runs (updated_at DESC, created_at DESC, id DESC);
CREATE INDEX runs_status ON runs (status);
CREATE INDEX runs_pipeline ON runs (pipeline_id);

CREATE TABLE stage_runs (
    insert_seq       INTEGER PRIMARY KEY AUTOINCREMENT,
    id               TEXT    NOT NULL UNIQUE,
    run_id           TEXT    NOT NULL,
    stage            TEXT    NOT NULL,
    attempt          INTEGER NOT NULL,
    visit            INTEGER NOT NULL,
    retry_index      INTEGER NOT NULL,
    idempotency_key  TEXT    NOT NULL,
    state            TEXT    NOT NULL,
    outcome          TEXT,
    ending           TEXT,
    fields           BLOB,
    token_hash       TEXT,
    adapter_run_id   BLOB,
    session_key      BLOB,
    turns_used       INTEGER NOT NULL,
    dispatch_seq     INTEGER NOT NULL,
    dispatched_at    INTEGER,
    observed_at      INTEGER,
    start_error      BLOB,
    runtime_provider BLOB,
    runtime_model    BLOB,
    created_at       INTEGER NOT NULL,
    started_at       INTEGER,
    ended_at         INTEGER,
    deadline_at      INTEGER,
    held_since       INTEGER,
    wake_at          INTEGER,
    progress_note    BLOB,
    progress_at      INTEGER,
    progress_seq     INTEGER,
    wait_reason      BLOB,
    abort_run_id     BLOB,
    abort_attempts   INTEGER NOT NULL,
    abort_next_at    INTEGER,
    reserved_until   INTEGER,
    version          INTEGER NOT NULL
);

CREATE UNIQUE INDEX stage_runs_idempotency_key ON stage_runs (idempotency_key);
CREATE INDEX stage_runs_run_stage ON stage_runs (run_id, stage, attempt);
CREATE INDEX stage_runs_run_created ON stage_runs (run_id, created_at, insert_seq);
CREATE INDEX stage_runs_created ON stage_runs (created_at, insert_seq);
CREATE INDEX stage_runs_state ON stage_runs (state);
CREATE INDEX stage_runs_token_hash ON stage_runs (token_hash, insert_seq) WHERE token_hash IS NOT NULL;
CREATE INDEX stage_runs_wake_at ON stage_runs (wake_at, created_at, insert_seq) WHERE wake_at IS NOT NULL;
CREATE INDEX stage_runs_abort_next_at ON stage_runs (abort_next_at, created_at, insert_seq) WHERE abort_run_id IS NOT NULL;
CREATE INDEX stage_runs_observed_at ON stage_runs (observed_at, created_at, insert_seq) WHERE dispatched_at IS NOT NULL;

CREATE TABLE transitions (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    run_id       TEXT    NOT NULL,
    stage_run_id TEXT,
    from_state   TEXT,
    to_state     TEXT    NOT NULL,
    event        TEXT    NOT NULL,
    outcome      TEXT,
    actor        BLOB    NOT NULL,
    at           INTEGER NOT NULL,
    detail       BLOB
);

CREATE INDEX transitions_run ON transitions (run_id, id);
CREATE INDEX transitions_stage_event ON transitions (stage_run_id, event, id);

CREATE TABLE gates (
    stage_run_id  TEXT    PRIMARY KEY,
    kind          TEXT    NOT NULL,
    waiting_on    BLOB,
    remind_at     INTEGER,
    resolved_by   BLOB,
    resolved_at   INTEGER,
    prompt        BLOB,
    outcomes      BLOB,
    poll_at       INTEGER,
    poll_failures INTEGER NOT NULL,
    poll_error    BLOB
);

CREATE TABLE limits (
    scope        TEXT    NOT NULL,
    key_hash     BLOB    NOT NULL,
    key          BLOB    NOT NULL,
    paused_until INTEGER NOT NULL,
    reason       BLOB,
    set_at       INTEGER NOT NULL,
    PRIMARY KEY (scope, key_hash)
);
