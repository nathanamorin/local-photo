-- Content-addressed blobs. One row per distinct file content (SHA-256),
-- shared by every album file with the same bytes. Tracks where the bytes
-- are known to be good: the local cache and the archive object store.
CREATE TABLE blobs (
    sha256              text PRIMARY KEY CHECK (sha256 ~ '^[0-9a-f]{64}$'),
    size                bigint NOT NULL CHECK (size >= 0),
    md5                 text NOT NULL CHECK (md5 ~ '^[0-9a-f]{32}$'),
    -- present: in the cache and last hash check matched.
    -- missing: not in the cache (never written, or lost).
    -- corrupt: in the cache but the bytes didn't hash to sha256.
    -- evicted: deliberately removed to save space (restored on read).
    cache_state         text NOT NULL DEFAULT 'missing'
                        CHECK (cache_state IN ('present', 'missing', 'corrupt', 'evicted')),
    cache_verified_at   timestamptz,
    -- present: uploaded and verified (size, Content-MD5, sha256 metadata).
    archive_state       text NOT NULL DEFAULT 'missing'
                        CHECK (archive_state IN ('present', 'missing', 'corrupt')),
    archive_key         text NOT NULL DEFAULT '',
    archive_verified_at timestamptz,
    last_accessed_at    timestamptz NOT NULL DEFAULT now(),
    created_at          timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX blobs_cache_check ON blobs (cache_state, cache_verified_at);
CREATE INDEX blobs_archive_check ON blobs (archive_state, archive_verified_at);

-- Albums live at a slash-separated path. Every proper prefix of an album's
-- path is a directory; an album can't sit inside another album (enforced
-- by the application under a table lock).
CREATE TABLE albums (
    id          uuid PRIMARY KEY,
    path        text NOT NULL UNIQUE,
    description text NOT NULL DEFAULT '',
    created_by  text NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    updated_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX albums_path_pattern ON albums (path text_pattern_ops);

-- A file in one catalog of one album. Rows are soft-deleted (deleted_at)
-- so an overwrite or delete keeps history and never orphans archive data.
CREATE TABLE files (
    id           uuid PRIMARY KEY,
    album_id     uuid NOT NULL REFERENCES albums (id) ON DELETE CASCADE,
    catalog      text NOT NULL,
    rel_path     text NOT NULL,
    sha256       text NOT NULL REFERENCES blobs (sha256),
    size         bigint NOT NULL,
    content_type text NOT NULL DEFAULT 'application/octet-stream',
    modified_at  timestamptz,
    uploaded_by  text NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    deleted_at   timestamptz,
    deleted_by   text
);
CREATE UNIQUE INDEX files_live_path ON files (album_id, catalog, rel_path) WHERE deleted_at IS NULL;
CREATE INDEX files_sha256 ON files (sha256);
CREATE INDEX files_live_catalog ON files (catalog) WHERE deleted_at IS NULL;

-- Resumable upload sessions. Bytes are staged on the cache volume; an
-- upload only becomes a file once the bytes are verified in the cache AND
-- the archive (state 'committed').
CREATE TABLE uploads (
    id           uuid PRIMARY KEY,
    album_id     uuid NOT NULL REFERENCES albums (id) ON DELETE CASCADE,
    catalog      text NOT NULL,
    rel_path     text NOT NULL,
    sha256       text NOT NULL CHECK (sha256 ~ '^[0-9a-f]{64}$'),
    size         bigint NOT NULL CHECK (size >= 0),
    content_type text NOT NULL,
    modified_at  timestamptz,
    overwrite    boolean NOT NULL DEFAULT false,
    received     bigint NOT NULL DEFAULT 0,
    state        text NOT NULL
                 CHECK (state IN ('receiving', 'finalizing', 'committed', 'failed', 'expired', 'aborted')),
    error        text NOT NULL DEFAULT '',
    attempts     integer NOT NULL DEFAULT 0,
    deduplicated boolean NOT NULL DEFAULT false,
    file_id      uuid REFERENCES files (id) ON DELETE SET NULL,
    created_by   text NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX uploads_state ON uploads (state, updated_at);

-- Integrity log: every verification failure and repair, for auditing.
CREATE TABLE integrity_events (
    id      bigserial PRIMARY KEY,
    at      timestamptz NOT NULL DEFAULT now(),
    sha256  text NOT NULL,
    target  text NOT NULL CHECK (target IN ('cache', 'archive')),
    kind    text NOT NULL,
    detail  text NOT NULL DEFAULT ''
);
CREATE INDEX integrity_events_at ON integrity_events (at);
