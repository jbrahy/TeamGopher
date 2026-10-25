-- Fail fast instead of queueing behind a long transaction on renderings (the FKs below take a lock on it).
-- Migrate runs each file in its own transaction, so SET LOCAL ends with it.
SET LOCAL lock_timeout = '5s';

CREATE TABLE rendering_helpers (
    intent_hash           char(64)    NOT NULL,
    lang                  text        NOT NULL CHECK (lang = 'go'),
    version               int         NOT NULL,
    helper_hash           char(64)    NOT NULL CHECK (helper_hash ~ '^[0-9a-f]{64}$'),
    helper_lang           text        NOT NULL CHECK (helper_lang = 'go'),
    helper_version        int         NOT NULL CHECK (helper_version > 0),
    helper_content_hash   char(64)    NOT NULL CHECK (helper_content_hash ~ '^[0-9a-f]{64}$'),
    helper_bundle_version text        NOT NULL CHECK (helper_bundle_version ~ '^bv1-[0-9a-f]{64}$'),
    created_at            timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (intent_hash, lang, version, helper_hash),
    CONSTRAINT rendering_helpers_not_self CHECK (helper_hash <> intent_hash),
    FOREIGN KEY (intent_hash, lang, version) REFERENCES renderings (intent_hash, lang, version) ON DELETE CASCADE,
    FOREIGN KEY (helper_hash, helper_lang, helper_version) REFERENCES renderings (intent_hash, lang, version) ON DELETE RESTRICT
);
CREATE INDEX rendering_helpers_helper_idx ON rendering_helpers (helper_hash, helper_lang, helper_version);
