# local-photo

Self-hosted storage for raw and processed photos. Files live in **albums**
organized in **directories**, each album split into **catalogs** (by default
`raw` and `processed`). Every file is kept in a **local cache** and in an
**archive object store** (any S3-compatible service, e.g. Backblaze B2), with
SHA-256 hashes in PostgreSQL to verify both copies. An upload only counts as
successful once the bytes are verified in **both** places.

The processed catalog is also published as a plain **symlinked directory
tree** mirroring the album structure, so other tools (a photo frame, Jellyfin,
an SMB share, a static gallery) can read the finished photos without knowing
anything about local-photo.

A Go **CLI** (`local-photo`) handles SSO login, uploads, downloads and
verification, and is designed to be driven by people and by other programs,
including AI agents.

```
family/                       <- directory
  2026/                       <- directory
    july-4/                   <- album
      raw/        IMG_0001.CR3, IMG_0001.CR3.xmp, ...
      processed/  day1/IMG_0001.jpg, ...
```

## How it works

```
 local-photo CLI ──HTTPS (bearer token)──▶ API listener :8081 ┐
 browser ──SSO gate (oauth2-proxy)──────▶ web listener :8080 ┤
                                                              ▼
                       ┌──────────────── server ────────────────────┐
                       │ staging ─hash─▶ cache (content-addressed) ──┼─▶ view/ (symlinks: processed only)
                       │                    │ PUT + Content-MD5      │
                       │                    ▼ stat/verify            │
                       │               archive bucket (S3/B2)        │
                       │ PostgreSQL: albums, files, blob hashes,     │
                       │             cache/archive state, uploads    │
                       └─────────────────────────────────────────────┘
```

**Upload pipeline.** The CLI hashes the file, then opens an upload session
with the SHA-256 and size. If the server already has those exact bytes
verified in both locations, the file is committed immediately with no
transfer (dedup). Otherwise the CLI sends 32 MiB chunks (resumable, safe to
retry; well under Cloudflare's 100 MB request limit) and asks the server to
finalize. The server then:

1. re-hashes the staged bytes and rejects them if they don't match the
   declared SHA-256/size;
2. moves them into the content-addressed cache (`cache/sha256/aa/bb/<sha>`,
   read-only, atomic rename + fsync);
3. uploads them to the archive as a single PUT with `Content-MD5` (the store
   rejects bytes corrupted in transit) and the SHA-256 as object metadata,
   then stats the object and checks size, MD5 ETag and metadata (optionally
   re-downloads and re-hashes it: `LOCAL_PHOTO_ARCHIVE_DEEP_VERIFY`);
4. only then creates the file record, in one transaction, and links it into
   the view.

If the archive is unreachable, finalization retries with backoff and the file
does **not** exist yet; the CLI keeps waiting and reports success only when
it is committed. Nothing is ever reported stored that isn't in both places.

**Ongoing verification.** A background scrub re-hashes every cached blob and
re-checks every archived object on a schedule (default every 30 days, within
a per-run byte budget), and on demand with `local-photo verify`. A bad copy
is repaired from the good one (cache restored from the archive, or archive
re-uploaded from the verified cache), and every failure or repair is
recorded as an integrity event (`local-photo status`, the Status page, and
`local_photo_integrity_events_total`).

**Cache size.** Set `LOCAL_PHOTO_CACHE_MAX_BYTES` to let the server evict the
least-recently-used blobs once the cache is over the limit. Only blobs
verified in the archive are evicted, never ones in the view catalog (the
symlinks point at them); evicted files are restored from the archive,
verified, on the next read.

**Deletes** are soft: overwritten and deleted files are kept as history, and
the archive never deletes blobs.

## The CLI

Install from a [release](https://github.com/nathanamorin/local-photo/releases)
binary, or with Go:

```bash
go install github.com/nathanamorin/local-photo/cmd/local-photo@latest
```

Sign in (opens your browser; the session is stored in
`~/.config/local-photo/` with mode 0600 and refreshes automatically):

```bash
local-photo login --server https://photo-api.example.com
local-photo login --device      # headless: prints a URL + code to approve on any device
```

Common commands:

```bash
local-photo upload family/2026/july-4 ~/Pictures/july-4 --create   # RAW -> raw, others -> processed
local-photo upload work/headshots exports/*.jpg --catalog processed
local-photo upload family/2026/july-4 ~/Pictures/july-4 --dry-run  # show the plan only
local-photo ls                                  # top-level directories and albums
local-photo ls family/2026/july-4 -c processed  # an album's files with cache/archive state
local-photo verify family/2026/july-4 --deep    # server re-hashes cache + archive copies
local-photo verify family/2026/july-4 --local ~/Pictures/july-4   # safe to delete the originals?
local-photo find ~/Pictures/IMG_0001.CR3        # where is this exact file stored?
local-photo download family/2026/july-4 ./july-4 -c processed
local-photo mv family/2026 archive/2026         # rename an album or a whole directory
local-photo albums create trips/iceland -d "Ring road, June"
local-photo rm family/2026/july-4 day1/blurry.jpg -c processed
local-photo status                              # storage health and integrity events
```

**Catalogs.** `--catalog auto` (the upload default) puts camera RAW formats
(`.CR3 .CR2 .NEF .ARW .DNG .RAF .ORF .RW2 …`) and their sidecars
(`IMG_1.CR3.xmp`, or `IMG_1.xmp` next to a RAW) in `raw`, and everything else
in `processed`. Directories keep their structure; hidden files are skipped.

### Using the CLI from scripts and AI agents

- Every command accepts `--json` (or `LOCAL_PHOTO_JSON=1`) and prints one JSON
  document on stdout; progress goes to stderr (silence it with `-q`).
- Exit codes: `0` ok, `1` error, `2` usage, `3` login required, `4` partial
  failure (some files failed, or verification found problems). In `--json`
  mode errors are also printed as `{"error", "kind", "exit_code"}`.
- Uploads are idempotent: re-running the same command skips files already
  stored and resumes interrupted transfers, so retrying on failure is safe.
- Each upload result has `status` `uploaded`, `deduplicated` (the server
  already had the bytes) or `failed` (with `error`). Only the first two mean
  the file is verified in the cache and the archive.
- Exit code 3 means a human must sign in. An agent can run
  `local-photo login --device`, relay the printed URL/code to the user, and
  wait for it to finish.
- `LOCAL_PHOTO_SERVER` and `LOCAL_PHOTO_TOKEN` (a bearer token for the API
  resource) override the stored configuration for non-interactive use.

See [docs/cli.md](docs/cli.md) for the full command reference and JSON
shapes.

## Authentication

There are two front doors, sharing one API (`/api/v1`):

| Listener | Who | Auth |
| --- | --- | --- |
| `:8080` web UI + API | browsers | Behind an SSO gate (e.g. oauth2-proxy + Pocket ID via Istio ext_authz) that injects `X-Auth-Request-User`. The server trusts that header here and fails closed (401) without it, so **only the gate may be able to reach this port** (NetworkPolicy). |
| `:8081` API | the CLI | Not behind the gate (its 302 login redirect only works for browsers). The server is its own OAuth 2.0 protected resource (RFC 9728): it verifies the IdP's JWT access tokens (RFC 9068) with `aud` = `LOCAL_PHOTO_OIDC_RESOURCE`, and uses their `sub` (the same value oauth2-proxy forwards) as the user. Client-supplied identity headers are ignored. |
| `:9090` | cluster | `/metrics`, `/healthz`; keep internal. |

The CLI discovers the IdP from `GET /api/v1/auth-config`, then runs the
authorization code flow with PKCE on a loopback redirect
(`http://127.0.0.1:38751/callback`), or the device authorization grant with
`--device`, requesting tokens for the API resource (RFC 8707). IdP setup:

1. Register the API resource (`https://photo-api.example.com`) so access
   tokens are issued as JWTs with that audience.
2. Create a **public** OIDC client (PKCE, no secret) for the CLI with
   callback URL `http://127.0.0.1:38751/callback`; enable the device code
   grant and refresh tokens (`offline_access`) if your IdP supports them.
3. Set `LOCAL_PHOTO_OIDC_ISSUER`, `LOCAL_PHOTO_OIDC_RESOURCE` and
   `LOCAL_PHOTO_OIDC_CLIENT_ID` on the server.

The library is shared by everyone who can sign in; every album, file and
upload records who created it.

## Server configuration

All settings are environment variables (full list in
[`cmd/server/main.go`](cmd/server/main.go)):

| Variable | Default | |
| --- | --- | --- |
| `LOCAL_PHOTO_DB_DSN` | (required) | PostgreSQL connection string; the schema migrates on startup |
| `LOCAL_PHOTO_DATA_DIR` | `/data` | `cache/`, `staging/`, `view/`, `thumbs/` |
| `LOCAL_PHOTO_CATALOGS` | `raw,processed` | the catalogs every album has |
| `LOCAL_PHOTO_VIEW_CATALOG` | `processed` | catalog exposed in the symlinked view (`none` to disable) |
| `LOCAL_PHOTO_VIEW_DIR` | `<data>/view` | where the view is built |
| `LOCAL_PHOTO_ARCHIVE_ENDPOINT` / `_BUCKET` / `_PREFIX` | / / `local-photo/archive` | S3-compatible archive |
| `LOCAL_PHOTO_ARCHIVE_ACCESS_KEY` / `_SECRET_KEY` | | archive credentials |
| `LOCAL_PHOTO_ARCHIVE_DEEP_VERIFY` | `false` | re-download + re-hash each object after upload |
| `LOCAL_PHOTO_OIDC_ISSUER` / `_RESOURCE` / `_CLIENT_ID` | | CLI authentication (above) |
| `LOCAL_PHOTO_CACHE_MAX_BYTES` | `0` (never evict) | cache size limit |
| `LOCAL_PHOTO_CACHE_REVERIFY` / `LOCAL_PHOTO_ARCHIVE_REVERIFY` | `720h` | scrub interval per blob |
| `LOCAL_PHOTO_SCRUB_DEEP` | `false` | scrubs re-download archived objects |
| `LOCAL_PHOTO_MAX_FILE_BYTES` | 50 GiB | per-file limit |

**The symlinked view.** `view/<album path>/<file path>` is a relative symlink
into `cache/`, so the tree works wherever the volume is mounted, provided
`view/` and `cache/` stay side by side. It is updated as files are committed,
moved and deleted, and fully reconciled from the database daily (or with
`local-photo admin reconcile-view`).

## Backups and recovery

- **Photos:** the archive bucket *is* the off-site copy of every byte, kept
  verified by the scrub. Enable versioning / object lock on the bucket if you
  want protection against deletion through its credentials.
- **Metadata:** run PostgreSQL with continuous backups. The reference
  deployment uses CloudNativePG with base backups and WAL archiving to B2
  (point-in-time recovery, 30-day retention).
- **Belt and braces:** every day the server writes a gzipped JSON-lines
  manifest of the whole library (album, catalog, path, SHA-256, archive key)
  into the archive at `manifests/YYYY/MM/manifest-<time>.jsonl.gz` and
  `manifests/latest.jsonl.gz`. Even with the database and its backups gone,
  the archive alone is enough to rebuild the library.
- **Cache loss:** the cache is rebuilt from the archive automatically
  (scrub repair, or on first read).

## Development

```bash
make up            # server (hot reload) + PostgreSQL + SeaweedFS S3 in Docker
LOCAL_PHOTO_SERVER=http://localhost:8081 go run ./cmd/local-photo upload demo/album ./some-photos --create
open http://localhost:8080
```

The dev stack sets `LOCAL_PHOTO_DEV_USER=dev`, which stands in for SSO and
tokens. Never set it in a deployment.

Tests use a real PostgreSQL (each test gets its own schema):

```bash
make test-db       # throwaway postgres on :5434
make test          # gofmt, vet, go test -race ./...
```

Without `LOCAL_PHOTO_TEST_DATABASE_URL` the database tests are skipped.

## API

All under `/api/v1` on either listener. Highlights:

| | |
| --- | --- |
| `GET /config`, `GET /status`, `GET /me` | server catalogs/limits, storage health, identity |
| `GET /tree?path=` | a directory's subdirectories and albums |
| `GET/POST /albums`, `GET /albums/lookup?path=`, `GET/PATCH/DELETE /albums/{id}` | albums |
| `GET /albums/{id}/files?catalog=&prefix=` | files with cache/archive state |
| `POST /albums/{id}/verify?deep=` | streams NDJSON verification results |
| `POST /move` | rename an album or directory |
| `GET /files/{id}`, `/content`, `/thumbnail?size=`, `DELETE /files/{id}`, `GET /files/by-hash/{sha256}` | files |
| `POST /uploads`, `PATCH /uploads/{id}` (`Upload-Offset`), `POST /uploads/{id}/complete`, `GET /uploads/{id}` | resumable uploads |
| `POST /admin/scrub`, `/admin/reconcile-view`, `/admin/export-manifest` | maintenance |
| `GET /auth-config`, `GET /.well-known/oauth-protected-resource` | CLI login discovery (API listener, no auth) |

## License

MIT
