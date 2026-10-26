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
- Settings (environment of `burrow serve`; all four or none, a partial set refuses to start): `BURROW_GOOGLE_CLIENT_ID`,
  `BURROW_GOOGLE_CLIENT_SECRET`, `BURROW_SESSION_SECRET` (at least 32 bytes), `BURROW_PUBLIC_URL` (https origin).
  Optional: `BURROW_ALLOWED_DOMAIN`. With none set the web interface is off and its routes do not exist.

## Pages

All pages are server-rendered HTML with one small stylesheet, no script and no external resource; every value is
HTML-escaped. Only GET and HEAD are served (the sign-out form is the one POST). Page size is 50 rows (100 at most,
`?size=` on table pages); `?page=` runs from 1 to 100000. A value longer than 200 bytes is cut in a list and marked
`[truncated]`, with a "show full" link to its row page, which shows up to 1 MiB (cut on a character boundary and marked).

| Path | What it shows |
|---|---|
| `/` | Row counts of the catalog tables and the last 10 lookups. |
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

Every web response carries `Content-Security-Policy: default-src 'self'`, `X-Content-Type-Options: nosniff`,
`Referrer-Policy: no-referrer`, `X-Frame-Options: DENY` and `Cache-Control: no-store`.

## Public path

nginx proxies only `/`, `/functions`, `/tables`, `/trails`, `/static/` and `/auth/` to the service; every other path,
`/v1/` and `/healthz` included, is a 404 from nginx. See `deploy/nginx/burrow.example.org.conf` and `docs/deploy.md`.
