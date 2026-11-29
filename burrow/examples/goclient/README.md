# goclient

A worked example of the Burrow Go client (`github.com/TeamGopher/burrow/client`): look a contract up, print where the
function would come from, and on a miss ask Burrow to generate it, wait, and report the result.

```
goclient [-body] [-no-generate] <contract.json> [<vectors.json>]
```

- `BURROW_URL` (default `http://127.0.0.1:8085`) and `BURROW_TOKEN_FILE` (default `/etc/burrow-token/token`). The token
  is read from the file and never printed.
- Output: `origin <reused|lookup_missed|not_eligible> key <key>`. On `reused`: `inputs <names in stored order>` and
  `version <n> behavior <hash>` (the body only with `-body`). On a miss: `job <id>`, then `verified v<N>`,
  `failed <class> after <n> attempts`, or `unconfirmed suite <digest>` followed by
  `review the suite, then confirm with ConfirmVectors`. The example never confirms a suite itself.
- `-no-generate` stops after the lookup, even on a miss (no model call).
- Exit codes: 0 done, 1 error or failed job, 2 usage, 3 unconfirmed (as `burrow generate`).

## Run it on the box

The service listens on loopback on the box, so run it there. As `ubuntu`, after pulling `/srv/burrow`:

```
/srv/burrow/scripts/run-conformance.sh --example /srv/burrow/examples/hmac/contract.json
/srv/burrow/scripts/run-conformance.sh --example /srv/burrow/examples/clamp/contract.json
```

The script builds the example in the pinned golang image, runs it once as `gophermind` with `-no-generate`, and removes
it. For a function already stored and verified (hmac, and clamp once it is served) the output is `origin reused` and
0 qwen calls are made; a lookup makes one embedder call. For clamp before it is served the output is
`origin lookup_missed` and the run stops.
