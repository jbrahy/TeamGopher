package provider

// ErrModelNotFound: the provider answered 404 "model not found" (the server's
// Ollama did this on 2026-09-29 when a model was removed mid-run). The router
// skips that provider/model entry for the rest of the run and warns once.
type ErrModelNotFound struct{ Model string }

func (e ErrModelNotFound) Error() string { return "provider: model not found: " + e.Model }

// ErrTruncated: the reply ended with finish_reason "length", whether or not
// some text arrived: the model spent the whole token budget before finishing.
// The partial text is discarded. The router retries once
// on the same entry with a larger budget. It names the provider only.
type ErrTruncated struct{ Provider string }

func (e ErrTruncated) Error() string {
	return "provider " + e.Provider + ": reply truncated at the token limit"
}

// ErrEmptyReply: the reply had empty content for a reason other than the
// token limit. It names the provider only.
type ErrEmptyReply struct{ Provider string }

func (e ErrEmptyReply) Error() string { return "provider " + e.Provider + ": reply had empty content" }
