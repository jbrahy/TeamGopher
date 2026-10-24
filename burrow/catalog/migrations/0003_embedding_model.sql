ALTER TABLE functions ADD COLUMN embedding_model text;
CREATE INDEX functions_embedding_model_idx ON functions (embedding_model);
