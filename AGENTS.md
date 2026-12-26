# Working on seekout

Listing alerts: sources → seekers → alerters, plus price tracking and an MCP server. One Go binary with embedded
PocketBase, live at https://seekout.mau.guru (namespace and app `seekout`, manifests in home-k8s `apps/seekout`). GitHub
`mauza/seekout`, `main`, no CI. Read README.md first ("How it works", "Extending").

## Checks

- `go vet ./... && go test ./...`; `node --check web/app/app.js` after UI edits.
- UI: check desktop and ~390px. Inputs need an explicit `type=` to pick up the shared styles.
- `scripts/prod-test.sh` is the end-to-end pass; it writes `test-*` records to prod and deletes the pod once.

## Local QA on real data

Run against a copy of prod, never prod itself:

1. As superuser, `POST /api/backups`, download the zip, unpack it to a scratch `pb_data`.
2. Before first boot: `sqlite3 pb_data/data.db "update sources set enabled=0; update alerters set enabled=0; update users
   set tokenKey=lower(hex(randomblob(25)))"`. Otherwise the copy polls URE/KSL and pings the user's phone, and tokens
   minted in it are valid on prod.
3. `go run . serve --http=127.0.0.1:8090 --dir=<copy>`; sign in with `go run . mcp-token <email> --dir=<copy>`.
4. Pricing prompt changes: `seekout pricing backfill --days 30` on the copy (`SEEKOUT_LLM_URL`/`SEEKOUT_LLM_KEY`, the
   LiteLLM master key), then read the verdicts.

## Traps

- `app.Save` skips the collection API rules but runs the validate hooks in `internal/hooks`: per-user checks that must
  hold everywhere go there. `users.admin` is set only by the `seekout admin` CLI.
- LiteLLM drops `response_format` for the ChatGPT models, so pricing forces a tool call.
- URE needs the page's CSRF token on every XHR (else 200 + empty body). KSL needs a browser User-Agent and only page 1 is
  reachable. FBM needs Chrome `Sec-Fetch-*` headers (else 400) and shows only page 1, up to 24 listings.
- Stored listings are never updated after first sight (status and price go stale). Known gap, not a bug to fix silently.
- Boot upserts the superuser from the secret, which invalidates superuser tokens: re-authenticate after a rollout.
- A password login from a new IP emails the account an alert, and Traefik spreads you across pod IPs. Log in once and reuse
  the token, or use `seekout mcp-token`.

## Release

Verified changes ship without asking: bump `version` in `main.go`, push `main`, `scripts/release "<why>"`. Replicas stay 1
with `Recreate` (embedded SQLite).

- Logs are in PocketBase's `_logs` table, not stdout (stdout is empty): `pb seekout logs`.
- A source's failures land in its `last_error`; check it after source edits.
