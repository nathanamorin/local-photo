# local-photo CLI reference

`local-photo <command> --help` prints the full help for any command. This page
summarizes the commands and the JSON each prints with `--json`, for scripts
and AI agents.

## Conventions

| | |
| --- | --- |
| Server | `--server URL`, else `$LOCAL_PHOTO_SERVER`, else the server from `login` |
| Auth | stored session (`~/.config/local-photo/credentials.json`, auto-refreshed), or `$LOCAL_PHOTO_TOKEN` |
| Config dir | `$LOCAL_PHOTO_CONFIG_DIR`, else `$XDG_CONFIG_HOME/local-photo`, else `~/.config/local-photo` |
| Output | human text on stdout; `--json` (or `LOCAL_PHOTO_JSON=1`) prints one JSON document; progress on stderr; `-q` silences progress |
| Exit codes | `0` ok · `1` error · `2` usage · `3` login required · `4` partial failure |

On failure in `--json` mode, stdout gets:

```json
{"error": "album \"x\" doesn't exist; pass --create to create it", "kind": "usage", "exit_code": 2}
```

`kind` is one of `error`, `usage`, `login_required`, `partial_failure`. For
`partial_failure` the command's normal JSON document (with per-item results)
is printed first.

## Typical agent workflow

```bash
local-photo whoami --json || {            # exit 3: needs a human to sign in
  local-photo login --device              # relay the printed URL/code to the user
}
local-photo upload "family/2026/july-4" ./july-4 --create --json > result.json
# exit 0: every file is verified in the server's cache AND archive
# exit 4: inspect result.json .results[] where .status == "failed"; re-running is safe
local-photo verify "family/2026/july-4" --local ./july-4 --json   # before deleting originals
```

## Commands

### `login`, `logout`, `whoami`, `config`

```bash
local-photo login --server https://photo-api.example.com [--device] [--no-browser] [--port 38751]
```

`login --json` → `{"server", "user_id", "expires_at", "refreshable"}`.
`whoami --json` → `{"user_id", "email", "server"}`.
`config --json` → `{"config_dir", "cli": {...}, "server": {"version", "catalogs", "view_catalog", "max_file_bytes", "chunk_bytes"}}`.

### `upload <album> <file | dir>...`

| Flag | |
| --- | --- |
| `-c, --catalog` | catalog name, or `auto` (default: RAW + sidecars → `raw`, others → `processed`) |
| `--create` | create the album if missing (otherwise a missing album is exit 2) |
| `--overwrite` | replace a file at the same path with different content (old version stays archived) |
| `--prefix DIR` | upload into this directory inside the catalog |
| `--include-hidden` | include dotfiles (skipped by default) |
| `--dry-run` | print the plan: `{"album", "plan": [{"local_path", "catalog", "path", "size", "error"}]}` |
| `-j, --jobs` | parallel files (default 4) |
| `--wait` | max wait per file for server verification (default 1h) |

Directories keep their structure relative to the directory given. Output:

```json
{
  "album": "family/2026/july-4",
  "results": [
    {"album": "family/2026/july-4", "catalog": "raw", "path": "day1/IMG_0001.CR3",
     "local_path": "july-4/day1/IMG_0001.CR3", "sha256": "9d23…", "size": 73400320,
     "status": "uploaded", "file_id": "…", "upload_id": "…", "deduplicated": false}
  ],
  "summary": {"uploaded": 5, "deduplicated": 1, "failed": 0}
}
```

`status`: `uploaded` | `deduplicated` (bytes were already stored; nothing
sent) | `failed` (see `error`). Only `uploaded`/`deduplicated` mean the file
is verified in both the cache and the archive.

### `ls [directory | album]`

- Directory (or none for the root) → `{"path", "directories": [{"path", "name", "albums"}], "albums": [Album]}`
- Album → `{"album": Album, "files": [File]}` (`-c` limits to one catalog)

`Album`: `{"id", "path", "name", "directory", "description", "created_by", "created_at", "updated_at", "catalogs": {"raw": {"files", "bytes"}, ...}}`

`File`: `{"id", "album_id", "album_path", "catalog", "path", "name", "sha256", "size", "content_type", "modified_at", "uploaded_by", "created_at", "cache_state", "cache_verified_at", "archive_state", "archive_verified_at"}`
(`cache_state`: `present` | `missing` | `corrupt` | `evicted`; `archive_state`: `present` | `missing` | `corrupt`)

### `albums list|create|show|describe|delete`

```bash
local-photo albums create trips/iceland -d "Ring road"   # {"album": Album, "created": bool}; existing album = created false
local-photo albums list --prefix family                  # {"albums": [Album]}
local-photo albums show trips/iceland                    # Album
local-photo albums describe trips/iceland "New text"     # Album
local-photo albums delete trips/iceland                  # only when it has no files
```

An album can't be created inside another album or over a directory that
contains albums (exit 1, HTTP 409 message).

### `mv <from> <to>`

Renames an album or every album under a directory. → `{"moved": [{"from", "to"}]}`

### `rm <album> <path>... -c <catalog>`

Soft-deletes files (bytes stay archived). → `{"results": [{"path", "status": "deleted"|"not_found"|"failed", "sha256", "error"}]}`

### `find <sha256 | local file>...`

→ `{"results": [{"input", "sha256", "stored": bool, "matches": [File]}]}`. Exit 4 if any input isn't stored.

### `verify <album>`

- Server-side (default): re-hash cached copies and check archived objects
  (`--deep`: download and re-hash), repairing bad copies.
  → `{"album", "files": [{"file_id", "catalog", "path", "sha256", "size", "cache", "archive", "detail", "ok"}], "summary": {"files", "problems", "deep", "ok"}}`
  (`cache`/`archive`: `ok` | `repaired` | `missing` | `corrupt` | `evicted` | `error`)
- `--local DIR` (with the same `--catalog`/`--prefix` used to upload):
  → `{"album", "local", "ok", "problems", "results": [{"local_path", "catalog", "path", "sha256", "status", "detail"}]}`
  (`status`: `stored` | `missing` | `different` | `unarchived` | `error`)

Exit 4 if anything isn't OK.

### `download <album> [dest]`

Writes `dest/<catalog>/<path>` (or `dest/<path>` with `-c`), verifying each
SHA-256; files already present with the right hash are skipped.
→ `{"album", "destination", "results": [{"catalog", "path", "local_path", "sha256", "status": "downloaded"|"skipped"|"failed", "error"}], "summary"}`

### `status`

→ `{"albums", "files": {catalog: n}, "blobs", "bytes", "cache": {state: {"blobs", "bytes"}}, "archive": {...}, "uploads": {state: n}, "recent_problems": [{"at", "sha256", "target", "kind", "detail"}], "catalogs", "view_catalog"}`

### `admin scrub|reconcile-view|export-manifest`

Start a scrub pass, rebuild the symlinked view, or write the library manifest
to the archive now.
