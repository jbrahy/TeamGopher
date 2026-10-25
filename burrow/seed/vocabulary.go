package seed

// Verbs is the controlled verb list. Every verb is already canonical in the
// contract package, so the key path shows the verb as written.
var Verbs = []string{"Allocate", "Chunk", "Compare", "Compute", "Convert", "Count", "Create", "Dedupe", "Difference",
	"Escape", "Format", "Hash", "Intersect", "Parse", "Round", "Shift", "Sign", "Sort", "Split", "Truncate", "Union",
	"Validate", "Window", "Wrap"}

// Domains is the controlled list of first object segments.
var Domains = []string{"Backoff", "Base64URL", "Bytes", "CSV", "Date", "Duration", "Email", "HMAC", "HTML", "Hex",
	"ISBN", "KeyValue", "List", "Luhn", "Markdown", "Money", "Number", "Page", "Query", "RateLimit", "SHA256", "Semver",
	"Set", "ShortCode", "String", "Text", "ULID", "URL", "UUID"}

// Events are the ledger events.
var Events = []string{"authored", "implemented", "local_pass", "local_fail", "adjudicated", "mutant_killed",
	"mutant_survived", "dropped", "seeded", "skipped", "calibration"}

// Roles are the ledger roles.
var Roles = []string{"author", "implementer", "controller", "adjudicator"}

// Models are the ledger models.
var Models = []string{"opus", "sonnet", "qwen", "none"}

// Verdicts are the adjudicator verdicts a ledger line may carry.
var Verdicts = []string{"vector_wrong", "body_wrong", "spec_ambiguous", "mutant_equivalent", "suite_weak"}
