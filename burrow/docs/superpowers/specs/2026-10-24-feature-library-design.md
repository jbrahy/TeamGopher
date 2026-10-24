# Design: Burrow feature library (features, options, presets and the control dial)

Repo: `~/Projects/TeamGopher/burrow`. Builds on `docs/design.md` (function library) and the Phase 1 to 4a code.
Written 2026-10-24 from a conversation with John. Items marked "John decided" came from him; items marked
"Builder's call" are choices made while writing this and are open to change.

## Intent and why

Burrow today stores single tested functions. A real product asks for bigger things: "a news listing", "a sign-in
flow", "a settings page". Each of those is a group of parts that fit together: several functions, the data shapes
they use, an interface, and a visual style, plus choices about how it should look and behave. Today an AI coding
system (GopherMind) has to assemble such a group from scratch every time, and a person who wants control has no
organized way to say how much of it they want to decide.

A feature library lets a project spec say "news listing" with one reference. When the spec is final, the user is
given choices about that feature, as many or as few as they asked for, and Burrow returns an organized, consistent
set of parts for the choices made, along with the alternatives that were available.

## Goals

1. A feature is a named, versioned bundle that links functions, data models, an interface definition and a style
   definition, each with options (John decided).
2. A project spec can hold a reference to a feature. The reference is resolved only when the spec is finalized
   (John decided).
3. One control dial for the whole project decides how many choices the user is asked about; the user can open any
   part of the plan and tune it up or down (John decided).
4. Styles and versions are both presets: named bundles of option values. The user picks a preset first and can
   then dig into individual options (John decided: start high level, allow granular change).
5. Interface and style definitions are neutral, like function contracts, so any framework can render them (John
   decided).
6. Features come from two sources: written by hand, and proposed by the system from groups of parts it sees
   repeated across projects, with human approval before a proposal becomes a feature (John decided both; the
   approval rule is a builder's call).
7. Expansion is deterministic: the same spec, the same dial and the same overrides always resolve to the same set of
   parts.

## Non-goals and anti-goals

- Not a page builder or a visual editor. The user answers questions about options; they do not drag elements.
- No framework renderer in the first version (see the milestones). The first version returns definitions, not
  screens.
- Not a replacement for the function library: a feature links to functions that already exist and are verified
  there. It never stores unverified code of its own.
- Anti-goal: a feature that quietly changes. A feature version never changes after it is published; a changed
  feature is a new version.
- Anti-goal: an unverified part presented as verified. Parts Burrow cannot yet verify are labeled `unverified` in
  every response.

## Concepts

- **Feature**: identified by a path such as `content/news-listing` plus a version number. Immutable once published.
- **Part**: one of four kinds.
  - Function part: a reference to a Burrow function by intent key (it must already exist with a verified rendering
    for each language the feature supports).
  - Model part: a neutral data shape (the existing neutral type grammar: string, int64, float64, bool, bytes,
    list, map, optional, record), for example Article with title, summary, body, published_at, tags.
  - Interface part: a neutral description of what is shown and what the user can do (lists, fields shown, actions,
    navigation), written without reference to any framework.
  - Style part: a neutral description of visual choices (density, layout, type scale, color roles, spacing).
- **Option**: a named choice on a feature with a set of allowed values, a default, and a size, `major` or `minor`
  (for example layout is major; page size is minor). An option says which parts it affects. An option can declare
  that it is only valid with certain values of other options.
- **Preset**: a named bundle of option values (for example "magazine", "compact"). Styles and versions are both
  presets. A preset can set structural options (which function variant, which interface layout) as well as visual
  ones.
- **Dial**: the project-wide control level. Three levels (builder's call): `hands-off` (every option takes its
  default or the chosen preset), `balanced` (major options are asked), `detailed` (all options are asked).
- **Override**: a per-part setting in the spec that raises or lowers the question depth for that feature or one of
  its parts, or sets an option value directly.
- **Feature reference**: an entry in the project spec naming a feature (and optionally a pinned version), plus the
  dial, overrides, chosen preset and answered options.
- **Expansion**: resolving a reference plus the answers into the concrete set of parts.

## How it works

1. While the spec is written, the planner adds feature references. Nothing is expanded.
2. When the spec is finalized, GopherMind asks Burrow for the questions for each referenced feature, given the
   dial and overrides. Burrow returns the presets first (the high-level choice) and then the options whose size is
   at or above the depth for that feature.
3. The user picks a preset and may change individual options. Unanswered options take the preset value, then the
   option default.
4. GopherMind asks Burrow to expand the reference with the answers. Burrow validates the answers (allowed values,
   option constraints), pins the feature version, and returns the organized set: function references with their
   verified renderings, model definitions, the interface definition and the style definition for the chosen
   options, each part labeled `verified` or `unverified`, and the list of alternatives that were available
   (other presets and the other values of each option).
5. The expansion result, including the pinned feature version and the resolved answers, is stored in the project
   spec so a rebuild reproduces it exactly.

## Milestones (John decided the order: logic and data first, visuals second)

- **Step 1: logic and data only.** One hand-written feature, `content/news-listing`: an Article model; a few pure
  functions (sort by date, filter by tag, paginate, shorten a summary); options such as sort order, page size,
  summary length, pagination style; two presets; neutral interface and style definitions stored and returned but
  `unverified`; the dial; expansion. Success: a spec with the reference at hands-off resolves to all defaults; at
  detailed the same reference yields the option questions; changing page size from 10 to 20 changes what is
  returned; the same inputs always give the same set; the returned functions are the verified ones already in
  Burrow.
- **Step 2: one renderer.** Turn interface and style definitions into a real screen for one framework, verified by
  a rendered screenshot compared against a reference image. Until then interface and style parts stay `unverified`.
- **Step 3: discovery.** Propose features from repeated groups of parts across projects; a human approves a
  proposal before it is published as a feature.

## Constraints and builder's calls

- Builder's call: features are defined in JSON (`burrow-feature/v1`), stored in the catalog database, immutable per
  version, with a fingerprint over the canonical definition like the function intent key. Model, interface and
  style parts carry their own fingerprints so differently worded but identical descriptions match.
- Builder's call: function parts are linked by intent key, so a feature only assembles functions Burrow already
  verifies; publishing a feature is refused if a referenced function has no verified rendering.
- Builder's call: the existing HTTP service is extended with feature endpoints (list questions, expand); the
  loopback-only, bearer-token rules still apply.
- Builder's call: option constraints are simple rules ("option A value X requires option B value in set Y"), not
  a general expression language.
- Builder's call: hands-off must always produce a complete valid expansion, so every option needs a default and
  every preset must satisfy the constraints; publishing a feature checks both.
- Constraint: everything runs on the existing infrastructure; nothing new is hosted on the laptop.
- Constraint: the current Burrow verification covers only pure Go functions (no effects, standard library only).
  Features in Step 1 may only link such functions.

## Rules settled after the builder check (all builder's calls unless noted)

- **Dial depth rule.** Depth levels are `hands-off`, `balanced`, `detailed`. A question is asked for an option only
  if the option is unanswered and its size passes the depth: hands-off asks nothing, balanced asks `major` options,
  detailed asks all. The preset choice itself is asked at balanced and detailed and skipped at hands-off, where the
  feature's declared default preset applies. An override replaces the project dial for its scope (a whole feature or
  one part). An answer already in the spec always wins and is never asked again; a later change of the dial never
  discards answers.
- **What an option does to a part.** Three kinds of effect only: (1) select one of several alternative parts (for
  example which listing layout or which function variant); (2) set a binding, a parameter value that the function is
  called with or the definition is configured with (page size, summary length); (3) set a field in an interface or
  style definition (density, columns). Functions keep fixed signatures; a binding is returned in the expansion as a
  named value for the caller to pass in, so "page size 10 to 20" changes the returned bindings, not the function.
- **Who owns the spec.** The project spec lives in GopherMind, not in Burrow. Burrow stays stateless for features: it
  answers "what are the questions" and "expand this reference with these answers" from the request alone, and
  GopherMind stores the dial, overrides, answers, pinned feature version and the expansion result. GopherMind's side
  needs to hold feature references and answers; that is a change to coordinate with the GopherMind session.
- **Pinning.** A published feature version pins the exact function renderings (function key and rendering version) it
  links. A newer verified rendering of a function does not change an existing feature version; publishing a feature
  that uses the newer rendering is a new feature version. The fingerprint covers the pins.
- **Step 1 contents.** Burrow holds only one verified function today (HMAC), so the news-listing functions (sort by
  date, filter by tag, paginate, shorten a summary) must be authored and verified as part of Step 1, Go only. The
  neutral type grammar has no date or time type: Step 1 stores `published_at` as int64 epoch milliseconds. A real
  timestamp type is a change to the neutral grammar (and to key stability) and is deferred.
- **Publishing.** Hand-written features are published through a CLI command run on the sandbox host (the write path
  stays out of the HTTP service in Step 1). Publishing runs the checks: every option has a default, every preset
  satisfies the constraints, every linked function has the pinned verified rendering. A feature record has a
  `provenance` field (`authored` now, `proposed` later) and a `status` field (`published` now) so Step 3 can add
  proposals without a schema change.

## Left to the builder

The exact JSON schema, table layout, endpoint shapes, how options reference parts, how constraints are stored and
checked, question ordering, the neutral interface and style vocabularies for Step 1, and how a feature author
validates a feature before publishing.

## Open items

- How the discovery proposal is generated (Step 3) is not designed here.
- How a screenshot reference is produced and compared (Step 2) is not designed here.
- Whether alternate "versions" ever need to differ in function set (not only in option values) is assumed yes, via
  presets that choose between function variants.
