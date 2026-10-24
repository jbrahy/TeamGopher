CREATE TABLE verifier_verdicts (
    want_hash       char(64)    NOT NULL,
    candidate_hash  char(64)    NOT NULL REFERENCES functions(intent_hash),
    verifier        text        NOT NULL,
    matched         boolean     NOT NULL,
    reason          text        NOT NULL,
    created_at      timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (want_hash, candidate_hash, verifier)
);
