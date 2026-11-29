CREATE TABLE test_vectors (
    intent_hash char(64) PRIMARY KEY REFERENCES functions(intent_hash),
    vectors     jsonb NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE renderings (
    intent_hash   char(64) NOT NULL REFERENCES functions(intent_hash),
    lang          text     NOT NULL,
    version       int      NOT NULL,
    body          text     NOT NULL,
    content_hash  char(64) NOT NULL,
    behavior_hash char(64) NOT NULL,
    status        text     NOT NULL CHECK (status IN ('candidate','verified','retired')),
    verified_at   timestamptz,
    created_at    timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (intent_hash, lang, version),
    CHECK (status <> 'verified' OR verified_at IS NOT NULL)
);
