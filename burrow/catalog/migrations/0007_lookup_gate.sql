-- Fail fast instead of queueing every build behind the ALTER TABLE below when a long transaction holds builds.
-- Migrate runs each file in its own transaction, so SET LOCAL ends with it.
SET LOCAL lock_timeout = '5s';

CREATE TABLE lookup_trails (
    id               bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    request_id       text        NOT NULL CHECK (request_id ~ '^[0-9a-f]{16}$'),
    created_at       timestamptz NOT NULL DEFAULT now(),
    intent_hash      char(64)    NOT NULL CHECK (intent_hash ~ '^[0-9a-f]{64}$'),
    intent_path      text        NOT NULL CHECK (length(intent_path) BETWEEN 1 AND 512),
    result           text        NOT NULL CHECK (result IN ('hit','miss')),
    reason           text        CHECK (reason IN ('no_candidate','all_failed','ambiguous','not_eligible')),
    hit_hash         char(64)    REFERENCES functions(intent_hash),
    hit_version      int         CHECK (hit_version > 0),
    bundle_version   text        CHECK (bundle_version ~ '^bv1-[0-9a-f]{64}$'),
    pinned           boolean     NOT NULL DEFAULT false,
    candidates       int         NOT NULL CHECK (candidates BETWEEN 0 AND 4),
    sandbox_runs     int         NOT NULL CHECK (sandbox_runs BETWEEN 0 AND 8),
    duration_ms      int         NOT NULL CHECK (duration_ms >= 0),
    trail            jsonb       NOT NULL CHECK (jsonb_typeof(trail) = 'object' AND octet_length(trail::text) <= 131072),
    request_contract jsonb       CHECK (request_contract IS NULL OR (jsonb_typeof(request_contract) = 'object'
        AND octet_length(request_contract::text) <= 32768)),
    request_vectors  jsonb       CHECK (request_vectors IS NULL OR (jsonb_typeof(request_vectors) = 'array'
        AND octet_length(request_vectors::text) <= 524288)),
    CONSTRAINT lookup_trails_hit_shape CHECK ((result = 'hit') = (reason IS NULL)
        AND (result = 'hit') = (hit_hash IS NOT NULL AND hit_version IS NOT NULL AND bundle_version IS NOT NULL)),
    CONSTRAINT lookup_trails_miss_no_hit_fields CHECK (result = 'hit'
        OR (hit_hash IS NULL AND hit_version IS NULL AND bundle_version IS NULL)),
    CONSTRAINT lookup_trails_not_eligible_ran_nothing CHECK (reason IS DISTINCT FROM 'not_eligible'
        OR (candidates = 0 AND sandbox_runs = 0)),
    CONSTRAINT lookup_trails_miss_keeps_request CHECK ((result = 'miss') = (request_contract IS NOT NULL)),
    CONSTRAINT lookup_trails_vectors_only_misses CHECK (result = 'miss' OR request_vectors IS NULL)
);
CREATE INDEX lookup_trails_created_idx ON lookup_trails (created_at);
CREATE INDEX lookup_trails_intent_idx  ON lookup_trails (intent_hash, created_at);
CREATE INDEX lookup_trails_miss_idx    ON lookup_trails (reason, created_at) WHERE result = 'miss';
CREATE VIEW miss_log AS
    SELECT id, request_id, created_at, intent_hash, intent_path, reason, request_contract, request_vectors, trail
    FROM lookup_trails WHERE result = 'miss';

CREATE TABLE rendering_provenance (
    intent_hash char(64)    NOT NULL,
    lang        text        NOT NULL,
    version     int         NOT NULL,
    project     text        NOT NULL CHECK (project ~ '^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$'),
    run_id      text        NOT NULL CHECK (run_id  ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$'),
    leaf_id     text        NOT NULL CHECK (leaf_id ~ '^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$'),
    source      text        NOT NULL CHECK (source IN ('store','generate')),
    recorded_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (intent_hash, lang, version, project, run_id, leaf_id),
    FOREIGN KEY (intent_hash, lang, version) REFERENCES renderings (intent_hash, lang, version) ON DELETE CASCADE
);
CREATE INDEX rendering_provenance_recent_idx ON rendering_provenance (intent_hash, lang, version, recorded_at DESC);

ALTER TABLE builds
    ADD COLUMN prov_project text CHECK (prov_project IS NULL OR prov_project ~ '^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$'),
    ADD COLUMN prov_run_id  text CHECK (prov_run_id  IS NULL OR prov_run_id  ~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$'),
    ADD COLUMN prov_leaf_id text CHECK (prov_leaf_id IS NULL OR prov_leaf_id ~ '^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$'),
    ADD CONSTRAINT builds_prov_all_or_none CHECK (
        (prov_project IS NULL) = (prov_run_id IS NULL) AND (prov_run_id IS NULL) = (prov_leaf_id IS NULL));
