CREATE EXTENSION IF NOT EXISTS vector;

CREATE TABLE functions (
    intent_hash   char(64)     PRIMARY KEY,
    intent_path   text         NOT NULL,
    canonical     text         NOT NULL,
    contract      jsonb        NOT NULL,
    embedding     vector(768),
    created_at    timestamptz  NOT NULL DEFAULT now()
);
CREATE INDEX functions_intent_path_idx ON functions (intent_path);
CREATE INDEX functions_embedding_idx ON functions
    USING hnsw (embedding vector_cosine_ops);
