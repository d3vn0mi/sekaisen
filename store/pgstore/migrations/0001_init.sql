-- The first schema. {{schema}} is replaced with the quoted schema identifier.
-- No table has a foreign key: engines sharing one schema must not serialise
-- their inserts on a parent row.

CREATE TABLE {{schema}}.meta (
    key   text PRIMARY KEY,
    value text NOT NULL
);

CREATE TABLE {{schema}}.definitions (
    pipeline_id text        NOT NULL,
    hash        text        NOT NULL,
    version     integer     NOT NULL,
    source      bytea       NOT NULL,
    loaded_at   timestamptz NOT NULL,
    PRIMARY KEY (pipeline_id, hash)
);

CREATE TABLE {{schema}}.briefs (
    pipeline_id text  NOT NULL,
    hash        text  NOT NULL,
    name        bytea NOT NULL,
    bytes       bytea NOT NULL,
    PRIMARY KEY (pipeline_id, hash, name)
);

CREATE TABLE {{schema}}.runs (
    id            text        COLLATE "C" PRIMARY KEY,
    pipeline_id   text        NOT NULL,
    def_hash      text        NOT NULL,
    inputs        json,
    status        text        NOT NULL,
    current_stage text,
    priority      integer     NOT NULL,
    created_at    timestamptz NOT NULL,
    updated_at    timestamptz NOT NULL,
    ended_at      timestamptz,
    version       bigint      NOT NULL
);

CREATE INDEX runs_queue ON {{schema}}.runs (priority DESC, created_at, id);
CREATE INDEX runs_recent ON {{schema}}.runs (updated_at DESC, created_at DESC, id DESC);
CREATE INDEX runs_status ON {{schema}}.runs (status);
CREATE INDEX runs_pipeline ON {{schema}}.runs (pipeline_id);

CREATE TABLE {{schema}}.stage_runs (
    id              text        COLLATE "C" PRIMARY KEY,
    run_id          text        COLLATE "C" NOT NULL,
    stage           text        NOT NULL,
    attempt         integer     NOT NULL,
    visit           integer     NOT NULL,
    retry_index     integer     NOT NULL,
    idempotency_key text        NOT NULL,
    insert_seq      bigint      GENERATED ALWAYS AS IDENTITY,
    state           text        NOT NULL,
    outcome         text,
    ending          text,
    fields          json,
    token_hash      text,
    adapter_run_id  bytea,
    session_key     bytea,
    turns_used      integer     NOT NULL,
    dispatch_seq    integer     NOT NULL,
    dispatched_at   timestamptz,
    observed_at     timestamptz,
    start_error     bytea,
    runtime_provider bytea,
    runtime_model   bytea,
    created_at      timestamptz NOT NULL,
    started_at      timestamptz,
    ended_at        timestamptz,
    deadline_at     timestamptz,
    held_since      timestamptz,
    wake_at         timestamptz,
    progress_note   bytea,
    progress_at     timestamptz,
    progress_seq    integer,
    wait_reason     bytea,
    abort_run_id    bytea,
    abort_attempts  integer     NOT NULL,
    abort_next_at   timestamptz,
    version         bigint      NOT NULL
);

CREATE UNIQUE INDEX stage_runs_idempotency_key ON {{schema}}.stage_runs (idempotency_key);
CREATE INDEX stage_runs_run_stage ON {{schema}}.stage_runs (run_id, stage, attempt);
CREATE INDEX stage_runs_run_created ON {{schema}}.stage_runs (run_id, created_at, insert_seq);
CREATE INDEX stage_runs_created ON {{schema}}.stage_runs (created_at, insert_seq);
CREATE INDEX stage_runs_state ON {{schema}}.stage_runs (state);
CREATE INDEX stage_runs_token_hash ON {{schema}}.stage_runs (token_hash, insert_seq) WHERE token_hash IS NOT NULL;
CREATE INDEX stage_runs_wake_at ON {{schema}}.stage_runs (wake_at, created_at, insert_seq) WHERE wake_at IS NOT NULL;
CREATE INDEX stage_runs_abort_next_at ON {{schema}}.stage_runs (abort_next_at, created_at, insert_seq) WHERE abort_run_id IS NOT NULL;
CREATE INDEX stage_runs_observed_at ON {{schema}}.stage_runs (observed_at NULLS FIRST, created_at, insert_seq) WHERE dispatched_at IS NOT NULL;

CREATE TABLE {{schema}}.transitions (
    id           bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    run_id       text        COLLATE "C" NOT NULL,
    stage_run_id text        COLLATE "C",
    from_state   text,
    to_state     text        NOT NULL,
    event        text        NOT NULL,
    outcome      text,
    actor        bytea       NOT NULL,
    at           timestamptz NOT NULL,
    detail       json
);

CREATE INDEX transitions_run ON {{schema}}.transitions (run_id, id);
CREATE INDEX transitions_stage_event ON {{schema}}.transitions (stage_run_id, event, id);

CREATE TABLE {{schema}}.gates (
    stage_run_id  text        COLLATE "C" PRIMARY KEY,
    kind          text        NOT NULL,
    waiting_on    bytea,
    remind_at     timestamptz,
    resolved_by   bytea,
    resolved_at   timestamptz,
    prompt        bytea,
    outcomes      json,
    poll_at       timestamptz,
    poll_failures integer     NOT NULL,
    poll_error    bytea
);

CREATE TABLE {{schema}}.limits (
    scope        text        COLLATE "C" NOT NULL,
    key_hash     bytea       NOT NULL,
    key          bytea       NOT NULL,
    paused_until timestamptz NOT NULL,
    reason       bytea,
    set_at       timestamptz NOT NULL,
    PRIMARY KEY (scope, key_hash)
);
