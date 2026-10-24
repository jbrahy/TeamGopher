CREATE TABLE builds (
    id                char(32)    PRIMARY KEY,
    intent_hash       char(64)    NOT NULL REFERENCES functions(intent_hash),
    lang              text        NOT NULL,
    origin            text        NOT NULL CHECK (origin IN ('cli','http')),
    status            text        NOT NULL CHECK (status IN ('queued','running','verified','failed')),
    translator        text        NOT NULL,
    reference_version int,
    version           int,
    error_class       text,
    created_at        timestamptz NOT NULL DEFAULT now(),
    started_at        timestamptz,
    finished_at       timestamptz,
    CHECK (error_class IS NULL OR error_class ~ '^[a-z][a-z_]{0,39}$'),
    CHECK (status <> 'verified' OR version IS NOT NULL),
    CHECK (status NOT IN ('verified','failed') OR finished_at IS NOT NULL)
);
CREATE INDEX builds_function_idx ON builds (intent_hash, lang, created_at);
CREATE TABLE build_attempts (
    build_id          char(32)    NOT NULL REFERENCES builds(id),
    attempt           int         NOT NULL CHECK (attempt BETWEEN 1 AND 4),
    status            text        NOT NULL CHECK (status IN ('verified','candidate','behavior_mismatch',
                          'compile_error','lint_error','timeout','sandbox_error','translator_error')),
    rendering_version int,
    detail            text        NOT NULL DEFAULT '',
    duration_ms       int         NOT NULL CHECK (duration_ms >= 0),
    created_at        timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (build_id, attempt)
);
