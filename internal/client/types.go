package client

import "time"

// These mirror the server's JSON (internal/library, internal/api) so the
// CLI doesn't link the server's database and object-store dependencies.

type ServerConfig struct {
	Version      string   `json:"version"`
	Catalogs     []string `json:"catalogs"`
	ViewCatalog  string   `json:"view_catalog"`
	MaxFileBytes int64    `json:"max_file_bytes"`
	ChunkBytes   int64    `json:"chunk_bytes"`
}

type AuthConfig struct {
	Issuer   string   `json:"issuer"`
	ClientID string   `json:"client_id"`
	Resource string   `json:"resource"`
	Scopes   []string `json:"scopes"`
}

type CatalogStats struct {
	Files int   `json:"files"`
	Bytes int64 `json:"bytes"`
}

type Album struct {
	ID          string                  `json:"id"`
	Path        string                  `json:"path"`
	Name        string                  `json:"name"`
	Directory   string                  `json:"directory"`
	Description string                  `json:"description"`
	CreatedBy   string                  `json:"created_by"`
	CreatedAt   time.Time               `json:"created_at"`
	UpdatedAt   time.Time               `json:"updated_at"`
	Catalogs    map[string]CatalogStats `json:"catalogs,omitempty"`
}

type Directory struct {
	Path   string `json:"path"`
	Name   string `json:"name"`
	Albums int    `json:"albums"`
}

type Tree struct {
	Path        string      `json:"path"`
	Directories []Directory `json:"directories"`
	Albums      []Album     `json:"albums"`
}

type File struct {
	ID                string     `json:"id"`
	AlbumID           string     `json:"album_id"`
	AlbumPath         string     `json:"album_path"`
	Catalog           string     `json:"catalog"`
	Path              string     `json:"path"`
	Name              string     `json:"name"`
	SHA256            string     `json:"sha256"`
	Size              int64      `json:"size"`
	ContentType       string     `json:"content_type"`
	ModifiedAt        *time.Time `json:"modified_at,omitempty"`
	UploadedBy        string     `json:"uploaded_by"`
	CreatedAt         time.Time  `json:"created_at"`
	CacheState        string     `json:"cache_state"`
	CacheVerifiedAt   *time.Time `json:"cache_verified_at,omitempty"`
	ArchiveState      string     `json:"archive_state"`
	ArchiveVerifiedAt *time.Time `json:"archive_verified_at,omitempty"`
}

type Upload struct {
	ID           string     `json:"id"`
	AlbumID      string     `json:"album_id"`
	AlbumPath    string     `json:"album_path"`
	Catalog      string     `json:"catalog"`
	Path         string     `json:"path"`
	SHA256       string     `json:"sha256"`
	Size         int64      `json:"size"`
	ContentType  string     `json:"content_type"`
	ModifiedAt   *time.Time `json:"modified_at,omitempty"`
	Overwrite    bool       `json:"overwrite"`
	Received     int64      `json:"received"`
	State        string     `json:"state"`
	Error        string     `json:"error,omitempty"`
	Attempts     int        `json:"attempts"`
	Deduplicated bool       `json:"deduplicated"`
	FileID       *string    `json:"file_id,omitempty"`
}

// Final reports whether the upload reached a terminal state.
func (u Upload) Final() bool {
	switch u.State {
	case "committed", "failed", "expired", "aborted":
		return true
	}
	return false
}

type UploadRequest struct {
	Album       string     `json:"album"`
	Catalog     string     `json:"catalog"`
	Path        string     `json:"path"`
	SHA256      string     `json:"sha256"`
	Size        int64      `json:"size"`
	ContentType string     `json:"content_type,omitempty"`
	ModifiedAt  *time.Time `json:"modified_at,omitempty"`
	Overwrite   bool       `json:"overwrite,omitempty"`
	CreateAlbum bool       `json:"create_album,omitempty"`
}

type FileCheck struct {
	FileID  string `json:"file_id"`
	Catalog string `json:"catalog"`
	Path    string `json:"path"`
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
	Cache   string `json:"cache"`
	Archive string `json:"archive"`
	Detail  string `json:"detail,omitempty"`
	OK      bool   `json:"ok"`
}

type VerifySummary struct {
	Files    int    `json:"files"`
	Problems int    `json:"problems"`
	Deep     bool   `json:"deep"`
	OK       bool   `json:"ok"`
	Error    string `json:"error,omitempty"`
}

type StateCount struct {
	Blobs int   `json:"blobs"`
	Bytes int64 `json:"bytes"`
}

type IntegrityEvent struct {
	At     time.Time `json:"at"`
	SHA256 string    `json:"sha256"`
	Target string    `json:"target"`
	Kind   string    `json:"kind"`
	Detail string    `json:"detail"`
}

type Status struct {
	Albums         int                   `json:"albums"`
	Files          map[string]int        `json:"files"`
	Blobs          int                   `json:"blobs"`
	Bytes          int64                 `json:"bytes"`
	Cache          map[string]StateCount `json:"cache"`
	Archive        map[string]StateCount `json:"archive"`
	Uploads        map[string]int        `json:"uploads"`
	RecentProblems []IntegrityEvent      `json:"recent_problems"`
	Catalogs       []string              `json:"catalogs"`
	ViewCatalog    string                `json:"view_catalog"`
}

type MoveResult struct {
	Moved []struct {
		From string `json:"from"`
		To   string `json:"to"`
	} `json:"moved"`
}
