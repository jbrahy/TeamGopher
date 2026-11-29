package ui

// Plain-language text for the pages. Everything a non-technical visitor reads that is not a stored value lives here or
// in the templates; the table and column descriptions are in one place so that a test can fail when the schema gains a
// table or a column nobody has described. Every statement is derived from docs/design.md, docs/api.md, README.md and the
// code; a fact that could not be checked there is left out. No description may be empty or contain an em dash.

// tableCopy describes one whitelisted table: a friendly name and what the table holds and why.
type tableCopy struct {
	Label string
	Blurb string
}

var tableCopies = map[string]tableCopy{
	"functions": {"Functions",
		"The pieces the library knows about. Each one is described by a contract: what goes in, what comes out and what can go wrong. This table has one row per piece and does not hold its code."},
	"test_vectors": {"Test sets",
		"The tests each function must pass. One row per function, holding its list of test cases and where they came from."},
	"renderings": {"Code versions",
		"The actual code of each function, one row per version and programming language. It says whether a version is tested and trusted, only proposed, or withdrawn."},
	"rendering_helpers": {"Building-block links",
		"Which other functions a code version builds on. A code version can reuse other stored functions as parts, called helpers. This table records each such link."},
	"rendering_provenance": {"Where code came from",
		"Who asked for a code version to be stored: the project, run and task labels that were sent along with it."},
	"lookup_trails": {"Lookups",
		"One row each time someone asked Burrow \"do you already have this?\", with the answer and how it was reached."},
	"builds": {"Builds",
		"Jobs that make a new code version: either translating an existing function into another programming language, or writing one from a contract. A job is queued, then runs, then ends verified, unconfirmed or failed."},
	"build_attempts": {"Build attempts",
		"Each try a build job made, up to four, with how it ended and how long it took."},
	"verifier_verdicts": {"Remembered double-checks",
		"Answers from an AI double-check of whether two differently worded requests mean the same thing, kept so the same question is not asked twice."},
	"schema_migrations": {"Setup steps",
		"The names of the database setup steps that have been applied. Only the names are shown."},
}

var columnCopies = map[string]map[string]string{
	"build_attempts": {
		"build_id":          "The build job this try belongs to.",
		"attempt":           "Which try this was, from 1 to 4.",
		"status":            "How the try ended, such as verified, compile_error or timeout.",
		"rendering_version": "The code version this try produced, if it produced one.",
		"detail":            "A short note about the outcome.",
		"duration_ms":       "How long the try took, in milliseconds.",
		"created_at":        "When the try was recorded.",
	},
	"builds": {
		"id":                "The job's own identifier.",
		"intent_hash":       "The fingerprint of the function the job is for.",
		"lang":              "The programming language being produced.",
		"origin":            "Who started the job: cli (a person at the command line) or http (a program using the web API).",
		"status":            "Where the job is: queued, running, verified, unconfirmed or failed.",
		"translator":        "The model or tool that did the translating or writing.",
		"reference_version": "For a translation, the code version it was translated from.",
		"version":           "The code version the job produced, once it has one.",
		"error_class":       "A short code for why a failed job failed.",
		"created_at":        "When the job was created.",
		"started_at":        "When the job started running.",
		"finished_at":       "When the job finished.",
		"kind":              "translate (convert an existing function to another language) or generate (write a new one from its contract).",
		"vectors_source":    "For a generated function, where its tests came from: caller (the asker) or model (an AI model).",
		"vectors_proposed":  "How many test cases a model proposed.",
		"vectors_accepted":  "How many of the proposed test cases were accepted.",
		"correlation":       "A label the asker attached to the job so they can find it again.",
		"prov_project":      "The project that asked for the job.",
		"prov_run_id":       "Which run of that project asked.",
		"prov_leaf_id":      "Which task within that run asked.",
	},
	"functions": {
		"intent_hash":     "The function's fingerprint: a code made from its contract, like a catalog number. The same contract always gives the same one.",
		"intent_path":     "A readable address built from the contract's subject and verb.",
		"canonical":       "The contract in standard wording. The fingerprint is made from this text.",
		"contract":        "The full contract as stored: inputs, outputs, kinds of failure and more.",
		"embedding_dims":  "How many numbers make up the function's meaning fingerprint, which is used to find close matches. Only the count is shown, never the numbers.",
		"embedding_model": "The AI model that made that meaning fingerprint.",
		"created_at":      "When the function was first stored.",
	},
	"lookup_trails": {
		"id":               "The number of this lookup.",
		"request_id":       "The identifier of the web request that asked.",
		"created_at":       "When the question was asked.",
		"intent_hash":      "The fingerprint of the function that was asked for.",
		"intent_path":      "The same function, as a readable address.",
		"result":           "hit (a stored piece was handed back) or miss (nothing was).",
		"reason":           "For a miss, why: no_candidate, all_failed, ambiguous or not_eligible.",
		"hit_hash":         "The fingerprint of the function that was handed back.",
		"hit_version":      "Which code version of it was handed back.",
		"bundle_version":   "A fingerprint of exactly what was handed back, including anything it builds on.",
		"pinned":           "Whether the asker named one exact version to use.",
		"candidates":       "How many stored functions were tried.",
		"sandbox_runs":     "How many times test code was run in the sandbox, a sealed test box, for this question.",
		"duration_ms":      "How long answering took, in milliseconds.",
		"trail":            "The full step-by-step record of the lookup, as stored.",
		"request_contract": "For a miss, the contract that was asked about, kept for review.",
		"request_vectors":  "For a miss, the asker's own tests, kept for review.",
	},
	"rendering_helpers": {
		"intent_hash":           "The fingerprint of the function whose code builds on another.",
		"lang":                  "The programming language of that code version.",
		"version":               "Which code version of it builds on the helper.",
		"helper_hash":           "The fingerprint of the function it builds on.",
		"helper_lang":           "The programming language of the helper.",
		"helper_version":        "Which code version of the helper it uses.",
		"helper_content_hash":   "A fingerprint of the helper's code when the link was made.",
		"helper_bundle_version": "A fingerprint of the helper as it was handed out, including what it builds on.",
		"created_at":            "When the link was recorded.",
	},
	"rendering_provenance": {
		"intent_hash": "The fingerprint of the function.",
		"lang":        "The programming language of the code version.",
		"version":     "The code version this record is about.",
		"project":     "The name of the project that asked for it to be stored.",
		"run_id":      "Which run of that project.",
		"leaf_id":     "Which task within that run.",
		"source":      "store (sent in ready-made) or generate (written by Burrow from a contract).",
		"recorded_at": "When this record was made.",
	},
	"renderings": {
		"intent_hash":   "The fingerprint of the function this code belongs to.",
		"lang":          "The programming language the code is written in.",
		"version":       "The version number, counting up from 1 for each function and language.",
		"body":          "The code itself.",
		"content_hash":  "A fingerprint of the code text.",
		"behavior_hash": "A fingerprint of the answers the code gave on its tests.",
		"status":        "verified (tested and trusted), candidate (proposed, not yet trusted) or retired (withdrawn).",
		"verified_at":   "When the code passed all its tests.",
		"created_at":    "When this version was stored.",
	},
	"schema_migrations": {
		"version": "The name of one database setup step that has been applied.",
	},
	"test_vectors": {
		"intent_hash":  "The fingerprint of the function these tests are for.",
		"vectors":      "The test cases. Each one has inputs and the expected answer, or the expected kind of failure.",
		"created_at":   "When the tests were stored.",
		"source":       "caller (sent by whoever stored the function) or model (proposed by an AI model).",
		"proposer":     "For model-written tests, which model proposed them.",
		"confirmed_at": "When model-written tests were confirmed. Until then, code that depends on them is not handed out.",
		"confirmed_by": "How they were confirmed: http, cli, or resubmit (the same set sent again).",
	},
	"verifier_verdicts": {
		"want_hash":      "The fingerprint of the request that was checked.",
		"candidate_hash": "The fingerprint of the stored function it was compared with.",
		"verifier":       "Which AI model did the double-check.",
		"matched":        "Whether the model judged the two to mean the same thing.",
		"reason":         "The model's short reason.",
		"created_at":     "When the answer was recorded.",
	},
}

// statusCopy explains the three states of a code version.
var statusCopy = map[string]string{
	"verified":  "tested and trusted",
	"candidate": "proposed, not yet trusted",
	"retired":   "withdrawn",
}

// resultCopy and reasonCopy explain the answer to a lookup.
var resultCopy = map[string]string{
	"hit":  "a stored piece passed all of the asker's tests and was handed back",
	"miss": "nothing was handed back",
}

var reasonCopy = map[string]string{
	"no_candidate": "nothing suitable to try: no stored piece was found, or none had the right shape of inputs and outputs",
	"all_failed":   "stored pieces were tried, but none passed all of the asker's tests",
	"ambiguous":    "more than one stored piece looked right and Burrow could not show they agree, so it refused to guess",
	"not_eligible": "the request needs the outside world (network, files, a database, the clock, randomness, settings or other programs), so Burrow does not look anything up for it",
}

// glossaryEntry is one term of the glossary on /about.
type glossaryEntry struct {
	ID, Term, Meaning string
}

// glossary lists the terms the site uses, in reading order. Every status, result and reason above must appear here.
var glossary = []glossaryEntry{
	{"function", "Function", "One reusable piece of code the library keeps, such as \"count the words in a text\". It is identified by its contract, not by a name."},
	{"contract", "Contract", "The promise a function makes: what goes in, what comes out, and what can go wrong. Two people who word the same need differently still get the same fingerprint, so they find the same function."},
	{"fingerprint", "Fingerprint", "A short code made from a contract, like a catalog number in a library. It is also called the intent hash or key."},
	{"code-version", "Code version", "One written-out copy of a function in one programming language. A function can have several. The technical word is rendering."},
	{"language", "Language", "The programming language a code version is written in."},
	{"tests", "Tests", "The cases a function must pass: each one gives inputs and the answer that is expected. The technical word is vectors. The person asking Burrow brings tests too."},
	{"sandbox", "Sandbox", "A sealed box with no internet access and very limited permissions, where code is run so that it cannot harm the machine."},
	{"verified", "Verified", "Tested and trusted. The code passed every test in the sandbox, so Burrow will hand it out."},
	{"candidate", "Candidate", "Proposed, not yet trusted. The code is kept on file but never handed out."},
	{"retired", "Retired", "Withdrawn. The code was taken out of service."},
	{"helper", "Helper", "Another stored function that a function builds on, so it does not have to repeat that work."},
	{"bundle", "Bundle", "A function together with the helpers it builds on, tested and handed out as one unit. It has its own fingerprint."},
	{"lookup", "Lookup", "A question someone asked Burrow: do you already have this? The asker sends a contract and their own tests."},
	{"hit", "Hit", "The answer to a lookup when a stored piece passed all of the asker's tests and was handed back."},
	{"miss", "Miss", "The answer to a lookup when nothing was handed back. A miss is fine: Burrow says no when it is not sure."},
	{"no_candidate", "no_candidate", "A kind of miss: there was nothing suitable to try. No stored piece was found, or none had the right shape of inputs and outputs."},
	{"all_failed", "all_failed", "A kind of miss: stored pieces were tried, but none passed all of the asker's tests."},
	{"ambiguous", "ambiguous", "A kind of miss: more than one stored piece looked right and Burrow could not show they agree, so it refused to guess."},
	{"not_eligible", "not_eligible", "A kind of miss: the request needs the outside world (network, files, a database, the clock, randomness, settings or other programs), so Burrow does not look anything up for it."},
	{"pinned", "Pinned", "A lookup where the asker named one exact version to use instead of letting Burrow search."},
	{"trail", "Trail", "The record of one lookup: what was asked, which stored pieces were tried, how each did on the tests, and the answer."},
}

// glossaryTerms returns the IDs of the glossary entries.
func glossaryTerms() map[string]bool {
	out := make(map[string]bool, len(glossary))
	for _, g := range glossary {
		out[g.ID] = true
	}
	return out
}
