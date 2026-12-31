package library

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/nathanamorin/local-photo/internal/paths"
	"github.com/nathanamorin/local-photo/internal/view"
)

// Album is a photo album at a slash-separated path. Every prefix of the
// path is a directory.
type Album struct {
	ID          uuid.UUID `json:"id"`
	Path        string    `json:"path"`
	Name        string    `json:"name"`
	Directory   string    `json:"directory"`
	Description string    `json:"description"`
	CreatedBy   string    `json:"created_by"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	// Catalogs maps catalog name to its live file count and bytes; filled
	// by GetAlbum/ListAlbums.
	Catalogs map[string]CatalogStats `json:"catalogs,omitempty"`
}

// CatalogStats summarizes one catalog of an album.
type CatalogStats struct {
	Files int   `json:"files"`
	Bytes int64 `json:"bytes"`
}

func (a *Album) fill() {
	a.Name = paths.Base(a.Path)
	a.Directory = paths.Parent(a.Path)
}

const albumCols = `id, path, description, created_by, created_at, updated_at`

func scanAlbum(row pgx.Row) (Album, error) {
	var a Album
	err := row.Scan(&a.ID, &a.Path, &a.Description, &a.CreatedBy, &a.CreatedAt, &a.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, ErrNotFound
	}
	a.fill()
	return a, err
}

// lockAlbums serializes album path changes, so the "no album inside
// another album" rule can't be raced.
func lockAlbums(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `LOCK TABLE albums IN SHARE ROW EXCLUSIVE MODE`)
	return err
}

// checkPlacement verifies an album may live at p: no album at an ancestor
// directory of p, and no album underneath p. ignore lists album IDs being
// moved (their old paths don't count).
func checkPlacement(ctx context.Context, tx pgx.Tx, p string, ignore []uuid.UUID) error {
	if ignore == nil {
		ignore = []uuid.UUID{}
	}
	anc := paths.Ancestors(p)
	if anc == nil {
		anc = []string{}
	}
	var clash string
	err := tx.QueryRow(ctx, `
		SELECT path FROM albums
		WHERE NOT (id = ANY($3))
		  AND (path = $1 OR path = ANY($2) OR left(path, length($1) + 1) = $1 || '/')
		LIMIT 1`, p, anc, ignore).Scan(&clash)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	switch {
	case clash == p:
		return conflictf("an album already exists at %q", p)
	case paths.IsWithin(p, clash):
		return conflictf("%q is inside album %q; albums can't contain other albums", p, clash)
	default:
		return conflictf("%q is a directory containing album %q", p, clash)
	}
}

// CreateAlbum creates an album at path. If one already exists there it is
// returned with created=false (so retries are harmless).
func (l *Library) CreateAlbum(ctx context.Context, path, description, user string) (Album, bool, error) {
	p, err := paths.Clean(path)
	if err != nil {
		return Album{}, false, invalidf("%v", err)
	}
	if existing, err := l.GetAlbumByPath(ctx, p); err == nil {
		return existing, false, nil
	}
	var a Album
	err = pgx.BeginFunc(ctx, l.db, func(tx pgx.Tx) error {
		if err := lockAlbums(ctx, tx); err != nil {
			return err
		}
		if err := checkPlacement(ctx, tx, p, nil); err != nil {
			return err
		}
		a, err = scanAlbum(tx.QueryRow(ctx, `
			INSERT INTO albums (id, path, description, created_by) VALUES ($1, $2, $3, $4)
			RETURNING `+albumCols, uuid.New(), p, strings.TrimSpace(description), user))
		return err
	})
	if err != nil {
		if errors.Is(err, ErrConflict) {
			// Lost a race with an identical create.
			if existing, gerr := l.GetAlbumByPath(ctx, p); gerr == nil {
				return existing, false, nil
			}
		}
		return Album{}, false, err
	}
	return a, true, nil
}

// GetAlbum returns an album with its catalog stats.
func (l *Library) GetAlbum(ctx context.Context, id uuid.UUID) (Album, error) {
	a, err := scanAlbum(l.db.QueryRow(ctx, `SELECT `+albumCols+` FROM albums WHERE id = $1`, id))
	if err != nil {
		return a, err
	}
	stats, err := l.catalogStats(ctx, []uuid.UUID{a.ID})
	a.Catalogs = stats[a.ID]
	return a, err
}

// GetAlbumByPath looks an album up by path.
func (l *Library) GetAlbumByPath(ctx context.Context, path string) (Album, error) {
	p, err := paths.Clean(path)
	if err != nil {
		return Album{}, invalidf("%v", err)
	}
	a, err := scanAlbum(l.db.QueryRow(ctx, `SELECT `+albumCols+` FROM albums WHERE path = $1`, p))
	if err != nil {
		return a, err
	}
	stats, err := l.catalogStats(ctx, []uuid.UUID{a.ID})
	a.Catalogs = stats[a.ID]
	return a, err
}

func (l *Library) catalogStats(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]map[string]CatalogStats, error) {
	out := map[uuid.UUID]map[string]CatalogStats{}
	for _, id := range ids {
		m := map[string]CatalogStats{}
		for _, c := range l.cfg.Catalogs.Names {
			m[c] = CatalogStats{}
		}
		out[id] = m
	}
	rows, err := l.db.Query(ctx, `
		SELECT album_id, catalog, count(*), coalesce(sum(size), 0)
		FROM files WHERE deleted_at IS NULL AND album_id = ANY($1)
		GROUP BY album_id, catalog`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var c string
		var s CatalogStats
		if err := rows.Scan(&id, &c, &s.Files, &s.Bytes); err != nil {
			return nil, err
		}
		out[id][c] = s
	}
	return out, rows.Err()
}

// ListAlbums returns every album at or under dir ("" = all), by path.
func (l *Library) ListAlbums(ctx context.Context, dir string) ([]Album, error) {
	d, err := paths.CleanOptional(dir)
	if err != nil {
		return nil, invalidf("%v", err)
	}
	rows, err := l.db.Query(ctx, `
		SELECT `+albumCols+` FROM albums
		WHERE $1 = '' OR path = $1 OR left(path, length($1) + 1) = $1 || '/'
		ORDER BY path`, d)
	if err != nil {
		return nil, err
	}
	var albums []Album
	for rows.Next() {
		a, err := scanAlbum(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		albums = append(albums, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	ids := make([]uuid.UUID, len(albums))
	for i, a := range albums {
		ids[i] = a.ID
	}
	stats, err := l.catalogStats(ctx, ids)
	if err != nil {
		return nil, err
	}
	for i := range albums {
		albums[i].Catalogs = stats[albums[i].ID]
	}
	if albums == nil {
		albums = []Album{}
	}
	return albums, nil
}

// Directory is a directory in the album tree.
type Directory struct {
	Path   string `json:"path"`
	Name   string `json:"name"`
	Albums int    `json:"albums"` // albums anywhere underneath
}

// Tree is the immediate contents of one directory.
type Tree struct {
	Path        string      `json:"path"`
	Directories []Directory `json:"directories"`
	Albums      []Album     `json:"albums"`
}

// ListTree returns the directories and albums directly inside dir.
func (l *Library) ListTree(ctx context.Context, dir string) (Tree, error) {
	d, err := paths.CleanOptional(dir)
	if err != nil {
		return Tree{}, invalidf("%v", err)
	}
	all, err := l.ListAlbums(ctx, d)
	if err != nil {
		return Tree{}, err
	}
	t := Tree{Path: d, Directories: []Directory{}, Albums: []Album{}}
	if d != "" && len(all) == 1 && all[0].Path == d {
		return t, invalidf("%q is an album, not a directory", d)
	}
	if d != "" && len(all) == 0 {
		return t, ErrNotFound
	}
	dirs := map[string]*Directory{}
	for _, a := range all {
		rest := a.Path
		if d != "" {
			rest = strings.TrimPrefix(a.Path, d+"/")
		}
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			name := rest[:i]
			sub := name
			if d != "" {
				sub = d + "/" + name
			}
			if dirs[sub] == nil {
				dirs[sub] = &Directory{Path: sub, Name: name}
			}
			dirs[sub].Albums++
			continue
		}
		t.Albums = append(t.Albums, a)
	}
	for _, v := range dirs {
		t.Directories = append(t.Directories, *v)
	}
	sort.Slice(t.Directories, func(i, j int) bool { return t.Directories[i].Path < t.Directories[j].Path })
	return t, nil
}

// UpdateAlbum changes an album's description.
func (l *Library) UpdateAlbum(ctx context.Context, id uuid.UUID, description string) (Album, error) {
	tag, err := l.db.Exec(ctx, `UPDATE albums SET description = $2, updated_at = now() WHERE id = $1`,
		id, strings.TrimSpace(description))
	if err != nil {
		return Album{}, err
	}
	if tag.RowsAffected() == 0 {
		return Album{}, ErrNotFound
	}
	return l.GetAlbum(ctx, id)
}

// DeleteAlbum removes an album that has no live files. Archived data is
// never deleted.
func (l *Library) DeleteAlbum(ctx context.Context, id uuid.UUID) error {
	return pgx.BeginFunc(ctx, l.db, func(tx pgx.Tx) error {
		var n int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM files WHERE album_id = $1 AND deleted_at IS NULL`, id).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return conflictf("album still has %d files; delete them first", n)
		}
		if _, err := tx.Exec(ctx, `UPDATE uploads SET state = 'aborted', updated_at = now()
			WHERE album_id = $1 AND state IN ('receiving', 'finalizing')`, id); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM albums WHERE id = $1`, id)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// MoveResult lists the albums a move renamed.
type MoveResult struct {
	Moved []struct {
		From string `json:"from"`
		To   string `json:"to"`
	} `json:"moved"`
}

// Move renames an album, or a whole directory of albums, from one path to
// another. The view is updated to match.
func (l *Library) Move(ctx context.Context, from, to string) (MoveResult, error) {
	var res MoveResult
	f, err := paths.Clean(from)
	if err != nil {
		return res, invalidf("from: %v", err)
	}
	t, err := paths.Clean(to)
	if err != nil {
		return res, invalidf("to: %v", err)
	}
	if f == t {
		return res, nil
	}
	if paths.IsWithin(t, f) {
		return res, invalidf("can't move %q inside itself", f)
	}
	type moved struct {
		id       uuid.UUID
		from, to string
	}
	var ms []moved
	err = pgx.BeginFunc(ctx, l.db, func(tx pgx.Tx) error {
		if err := lockAlbums(ctx, tx); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT id, path FROM albums
			WHERE path = $1 OR left(path, length($1) + 1) = $1 || '/' ORDER BY path`, f)
		if err != nil {
			return err
		}
		for rows.Next() {
			var m moved
			if err := rows.Scan(&m.id, &m.from); err != nil {
				rows.Close()
				return err
			}
			m.to = t + strings.TrimPrefix(m.from, f)
			ms = append(ms, m)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(ms) == 0 {
			return ErrNotFound
		}
		ids := make([]uuid.UUID, len(ms))
		for i, m := range ms {
			ids[i] = m.id
		}
		for _, m := range ms {
			if err := checkPlacement(ctx, tx, m.to, ids); err != nil {
				return err
			}
		}
		for _, m := range ms {
			if _, err := tx.Exec(ctx, `UPDATE albums SET path = $2, updated_at = now() WHERE id = $1`, m.id, m.to); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return res, err
	}
	for _, m := range ms {
		res.Moved = append(res.Moved, struct {
			From string `json:"from"`
			To   string `json:"to"`
		}{m.from, m.to})
		l.relinkAlbum(ctx, m.id, m.from, m.to)
	}
	return res, nil
}

// relinkAlbum moves an album's view links after a rename. Failures are
// logged; the periodic view reconcile repairs anything left behind.
func (l *Library) relinkAlbum(ctx context.Context, id uuid.UUID, from, to string) {
	if l.view == nil || l.cfg.Catalogs.View == "" {
		return
	}
	files, err := l.ListFiles(ctx, id, l.cfg.Catalogs.View, "")
	if err != nil {
		logViewErr(err)
		return
	}
	for _, f := range files {
		logViewErr(l.view.Unlink(from, f.Path))
		logViewErr(l.view.Link(view.Entry{AlbumPath: to, RelPath: f.Path, SHA256: f.SHA256}))
	}
}
