package seed

// Verbs is the controlled verb list. Every verb is already canonical in the
// contract package, so the key path shows the verb as written.
var Verbs = []string{"Allocate", "Chunk", "Compare", "Compute", "Convert", "Count", "Create", "Dedupe", "Difference",
	"Escape", "Find", "Format", "Hash", "Intersect", "Join", "Pad", "Parse", "Repeat", "Replace", "Reverse",
	"Round", "Shift", "Sign", "Sort", "Split", "Trim", "Truncate", "Union", "Validate", "Window", "Wrap"}

// Domains is the controlled list of first object segments.
var Domains = []string{"Adler32", "Backoff", "Base32", "Base58", "Base64", "Base64URL", "Bytes", "CRC16", "CRC32",
	"CSV", "Color", "DJB2", "Date", "Duration", "EAN", "Email", "FNV", "HMAC", "HTML", "Hex", "IBAN", "IPv4",
	"ISBN", "JSON", "KeyValue", "List", "Luhn", "MAC", "MD5", "Map", "Markdown", "Money", "Number", "Page",
	"Query", "RateLimit", "Regex", "SHA1", "SHA224", "SHA256", "SHA384", "SHA512", "Semver", "Set", "ShortCode",
	"String", "Text", "Time", "ULID", "URL", "UTF16", "UUID"}

// Events are the ledger events.
var Events = []string{"authored", "implemented", "local_pass", "local_fail", "adjudicated", "mutant_killed",
	"mutant_survived", "dropped", "seeded", "skipped", "calibration"}

// Roles are the ledger roles.
var Roles = []string{"author", "implementer", "controller", "adjudicator"}

// Models are the ledger models.
var Models = []string{"opus", "sonnet", "qwen", "none"}

// Verdicts are the adjudicator verdicts a ledger line may carry.
var Verdicts = []string{"vector_wrong", "body_wrong", "spec_ambiguous", "mutant_equivalent", "suite_weak"}
