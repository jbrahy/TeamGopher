ALTER TABLE test_vectors
    ADD COLUMN source       text NOT NULL DEFAULT 'caller' CHECK (source IN ('caller','model')),
    ADD COLUMN proposer     text,
    ADD COLUMN confirmed_at timestamptz,
    ADD COLUMN confirmed_by text CHECK (confirmed_by IS NULL OR confirmed_by IN ('http','cli','resubmit')),
    ADD CONSTRAINT test_vectors_model_proposer CHECK (source <> 'model' OR proposer IS NOT NULL),
    ADD CONSTRAINT test_vectors_confirm_pair CHECK ((confirmed_at IS NULL) = (confirmed_by IS NULL)),
    ADD CONSTRAINT test_vectors_caller_unconfirmed CHECK (source <> 'caller' OR confirmed_at IS NULL);
ALTER TABLE builds
    ADD COLUMN kind             text NOT NULL DEFAULT 'translate' CHECK (kind IN ('translate','generate')),
    ADD COLUMN vectors_source   text CHECK (vectors_source IS NULL OR vectors_source IN ('caller','model')),
    ADD COLUMN vectors_proposed int  CHECK (vectors_proposed IS NULL OR vectors_proposed BETWEEN 0 AND 12),
    ADD COLUMN vectors_accepted int  CHECK (vectors_accepted IS NULL OR vectors_accepted BETWEEN 0 AND 12),
    ADD COLUMN correlation      text CHECK (correlation IS NULL OR correlation ~ '^[!-~]{1,128}$'),
    ADD CONSTRAINT builds_generate_go CHECK (kind <> 'generate' OR lang = 'go');
ALTER TABLE builds DROP CONSTRAINT builds_status_check;
ALTER TABLE builds ADD CONSTRAINT builds_status_check
    CHECK (status IN ('queued','running','verified','unconfirmed','failed'));
ALTER TABLE builds ADD CONSTRAINT builds_unconfirmed_shape
    CHECK (status <> 'unconfirmed' OR (kind = 'generate' AND version IS NOT NULL AND finished_at IS NOT NULL));
ALTER TABLE build_attempts DROP CONSTRAINT build_attempts_status_check;
ALTER TABLE build_attempts ADD CONSTRAINT build_attempts_status_check
    CHECK (status IN ('verified','candidate','behavior_mismatch','compile_error','lint_error','timeout',
                      'sandbox_error','translator_error','generator_error'));
