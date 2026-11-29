# Burrow web browser (burrow.example.org)

A read-only view of the catalog in a browser, for John and anyone else with a `example.org` Google account. It shows
what is stored in the form it is stored in: raw rows, the stored JSON (pretty-printed, with the raw text one click
away) and the stored Go text. It has no write path: no editing, no delete, no retire, no store. Deployment is in
`docs/deploy.md` ("burrow.example.org (web browser)"); the plan is `docs/plans/2026-10-26-burrow-web-browser.md`.

The code is three packages inside the Burrow service, mounted on the same loopback listener as the API:
`web/auth` (Google sign-in and sessions), `web/browse` (the read-only catalog queries) and `web/ui` (the pages).
`burrow serve` mounts them only when the sign-in settings are present (below). The HTTP API under `/v1` and
`/healthz` is not changed by them in any way; public nginx does not proxy either.

## Login rules

- Google sign-in, authorization-code flow with PKCE (S256) and a `state` check, using the same OAuth client as
  gophermind.example.org. The redirect URI is `https://burrow.example.org/auth/callback`.
- Allowed: an id token from Google's token endpoint (over TLS) with issuer `accounts.google.com`, audience this client,
  not expired, `email_verified` true, an email whose domain is exactly `BURROW_ALLOWED_DOMAIN` (default `example.org`,
  compared after ASCII lowercasing, one `@`), and a hosted-domain claim `hd` equal to that domain. Anything else is
  refused with a plain "sign-in failed". The `hd` rule assumes example.org is a Google Workspace domain.
- Session: a signed cookie `__Host-burrow_session` (HttpOnly, Secure, SameSite=Lax, Path=/, no Domain), 12 hours,
  holding the email and the expiry; nothing is stored server side. The signing key is `BURROW_SESSION_SECRET`;
  rotating it signs everyone out. The domain is checked again on every request.
- Without a session a browser GET (Accept `text/html`) is redirected to `/auth/login`; every other request gets 401.
  The API bearer token does not open the web pages. After sign-in the browser always lands on `/`.
- Sign out is a POST to `/auth/logout` (the button in the nav bar); it clears both cookies and refuses a cross-origin
  `Origin`.
- Settings (environment of `burrow serve`, on the box in `/etc/burrow/web.env`, root:root 600, loaded by a systemd
  drop-in; the first four are all required or none, a partial set refuses to start): `BURROW_GOOGLE_CLIENT_ID`,
  `BURROW_GOOGLE_CLIENT_SECRET`, `BURROW_SESSION_SECRET` (at least 32 bytes), `BURROW_PUBLIC_URL` (https origin).
  Optional: `BURROW_ALLOWED_DOMAIN`. With none set the web interface is off and its routes do not exist.

## Local no-login mode

For a laptop with no network, where Google sign-in cannot work: `BURROW_WEB_LOCAL=1` serves the same read-only pages with
no sign-in. It starts only with a loopback listener and refuses to start with `BURROW_ALLOW_NONLOOPBACK=1` or with the
Google settings set. Every web request must carry a loopback `Host` header (`localhost`, `127.0.0.1` or `[::1]`, any
port), else 403, so another site cannot read the catalog by DNS rebinding. The nav bar shows no user and no sign-out
button, and `/auth/*` does not exist. The API token rules are unchanged. `deploy/local/compose.yaml` and
`scripts/local-up.sh` turn it on; the production unit never sets it. Open `http://localhost:8085/` (not the LAN address).

## Pages

All pages are server-rendered HTML with one small stylesheet, no script and no external resource; every value is
HTML-escaped. Only GET and HEAD are served (the sign-out form is the one POST). Page size is 50 rows (100 at most,
`?size=` on table pages); `?page=` runs from 1 to 100000. A value longer than 200 bytes is cut in a list and marked
`[truncated]`, with a "show full" link to its row page, which shows up to 1 MiB (cut on a character boundary and marked).

| Path | What it shows |
|---|---|
| `/` | A short welcome and what the site is, one card per kind of information with its row count and a one-line meaning, and the last 10 lookups explained in plain words. |
| `/about` | Burrow in plain words: what it is, why it exists, how it works in four steps, what "never hands back the wrong piece" means, what this site shows, and a glossary of every term the site uses. Linked from the nav bar and the home page. |
| `/functions` | Functions in intent-path order: key, verb, object, languages, counts of verified, candidate and retired renderings. `?q=` searches path, verb, object (case-insensitive, text matched literally) or a hash prefix. |
| `/functions/<key>` | One function (`<intent path>@<12 hex>`): the contract JSON as stored; the test suite (source, proposer, confirmation, vectors JSON); every rendering with its body in `<pre>`, content and behavior hash, bundle version, verified time, helper pins (linked), and provenance rows; the embedding's dimension and model (never the vector); the bundle tree of the served Go rendering as `burrow bundle` prints it, with `pinned_by`; a link to the raw `functions` row. |
| `/tables` | The whitelisted tables with their columns and row counts. |
| `/tables/<name>` | Raw rows of one table in primary key order, paged. |
| `/tables/<name>/<id>` | One row, every column in full, JSON pretty-printed with the raw text under "raw". |
| `/trails` | Lookup trails, newest first: time, function, result and reason, hit version and bundle version, candidates, milliseconds. |
| `/trails/<id>` | One trail with every stored column: the trail JSON, the request contract and the request vectors. |
| `/static/style.css` | The stylesheet. |

The bundle tree states, in `burrow bundle`'s words: `no served go rendering` (no verified Go rendering under a trusted
suite, for example an unconfirmed model suite), `closure_not_served` (a helper is not served; the tree is shown as
stored), or a note that the closure fails its integrity checks (a body that is not its content hash, a pin that is not a
helper's bundle version, and so on). The same checks the gate makes are run, read only.

## Plain-language text

The site is meant to be shown to people who are not engineers. Every page opens with a visible "About this page"
paragraph (no script, nothing hidden) saying what it shows and what to try. The wording lives in one place,
`web/ui/copy.go`: a friendly name and a description for each whitelisted table, a sentence for each column, the plain
meaning of the statuses (verified is "tested and trusted", candidate is "proposed, not yet trusted", retired is
"withdrawn"), the results and miss reasons (hit, miss, no_candidate, all_failed, ambiguous, not_eligible), and the
glossary shown on `/about`. Badges carry their meaning twice, in a `title` attribute and as small visible text, so it
works on a phone. The table pages have a "What the columns mean" guide (a collapsed `<details>` on narrow screens, always
open on wide ones, with no script). A test fails when a whitelisted table or column has no description, when a
description is left over for one that no longer exists, when a description is empty or has an em dash, when a badge term
is missing from the glossary, and when a link or a `#fragment` on any page goes nowhere. Every statement was derived from
`docs/design.md`, `docs/elevator-pitch.md`, `docs/api.md` and the code; a fact that could not be checked there was left out.

## The table whitelist

The pages read the tables named here and no others; table and column names come from a fixed list in the code, never
from the request, and a name outside it is a 404.

`build_attempts`, `builds`, `functions`, `lookup_trails`, `rendering_helpers`, `rendering_provenance`, `renderings`,
`schema_migrations`, `test_vectors`, `verifier_verdicts`.

Not shown: the `miss_log` view (the same rows as `lookup_trails`). A test fails when a migration adds a table or a column
that nobody has classified, so a new table is never shown by accident.

## What is never shown

- The service token, the database DSN, the Google client secret, the session secret and any other credential: none of
  them is in the catalog, and the web code never reads them into a page or a log line.
- Embedding vectors. `functions.embedding` is never selected; the pages show its dimension (`vector_dims`) and the
  model name only.
- `schema_migrations.applied_at`: that table shows the version names only.
- Anything outside the whitelist: no other table, no system catalog, no setting.

The catalog does hold content that callers and authors supplied, and it is shown as stored: stored function bodies, test
vectors and a miss trail's request contract and vectors (`lookup_trails`), compiler or translator output in
`build_attempts.detail`, the opaque `builds.correlation`, provenance names, and the model's reason in
`verifier_verdicts`. Treat the pages as seeing everything a catalog reader sees.

## How it reads

Every request runs its queries in one READ ONLY, REPEATABLE READ transaction with a 5 second statement timeout and a 20
second deadline for the whole page, and the transaction is always rolled back; a write attempted in it fails. Request
values (page, size, search, id, key) are only ever bound parameters, and text that Postgres would refuse (NUL, invalid
UTF-8) is turned away before a query. An error that is not a bad request or a not-found is a generic 500 page with a
request id; the cause is in the journal under that id and is never shown. The table counts on `/` and `/tables` are reused
for 5 seconds.

Every response on a web path, the sign-in redirects, refusals and 401s under `/auth/` included, carries
`Content-Security-Policy: default-src 'self'; frame-ancestors 'none'; form-action 'self'; base-uri 'none'`,
`X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer`, `X-Frame-Options: DENY`, `Cache-Control: no-store`
and an `X-Request-Id`. `ui.Mount` sets them; the API's own responses are not touched.

The web side has its own budget so page views cannot starve the API: `burrow serve` opens a separate pool of at most 3
connections for it (closed on shutdown), and at most 3 page calls run at once; a fourth gets a fast 503 "busy" page
with `Retry-After`, never a queue.

Each web request writes one line to the service log (the journal): `web: GET "/functions" 200 12ms id=<16 hex>
user="john@example.org"` (`user=-` when not signed in). The path is quoted (so a newline in it cannot forge a line) and
never has its query string; no cookie, sign-in code or token is logged. Successful sign-in and sign-out are logged as
`sign-in: "<email>"` and `sign-out: "<email>"`.

Limits that keep a page small: a function detail lists at most 50 renderings (a note says when there are more); a JSON
value over 16 KiB is shown once, raw and collapsed, and not also pretty-printed; the lookup-trail count stops at 10000
(shown as `10000+`) and the home page reads exactly the last 10 trails; table counts are reused for 5 seconds. A row id
in a URL is the primary key parts joined with `|`, each URL-escaped, with an empty part written `~`.

nginx and odd paths: nginx matches its locations on the normalized path (`//functions` and `/%2Ffunctions` are
`/functions` there) but passes the request line as sent, so such a path can reach the service. The service treats it as
what it literally is: `//functions` is not a web path, so it gets the API's answer (401 JSON without a bearer token),
never a web page; a test covers it. Public nginx 404s every path outside its web list anyway.

## Public path

nginx proxies only `/`, `/about`, `/functions`, `/tables`, `/trails`, `/static/` and `/auth/` to the service; every other path,
`/v1/` and `/healthz` included, is a 404 from nginx. See `deploy/nginx/burrow.example.org.conf` and `docs/deploy.md`.
