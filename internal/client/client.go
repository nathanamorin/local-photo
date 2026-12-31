// Package client is a Go client for the local-photo API, used by the CLI.
package client

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// TokenFunc returns a bearer token for a request ("" sends none).
type TokenFunc func(ctx context.Context) (string, error)

// Client talks to one local-photo server.
type Client struct {
	BaseURL   string
	HTTP      *http.Client
	Token     TokenFunc
	UserAgent string
}

// New returns a client for baseURL.
func New(baseURL string, token TokenFunc) *Client {
	return &Client{
		BaseURL: strings.TrimSuffix(baseURL, "/"),
		// No redirects: the SSO gate answers unauthenticated requests with
		// a 302 to a login page, which must surface as an error here.
		HTTP: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
		Token:     token,
		UserAgent: "local-photo-cli",
	}
}

// APIError is a non-2xx response.
type APIError struct {
	Status  int
	Message string
	Body    []byte
}

func (e *APIError) Error() string {
	return fmt.Sprintf("server returned %d: %s", e.Status, e.Message)
}

// IsAuth reports whether err means the caller must (re)authenticate.
func IsAuth(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == http.StatusUnauthorized
}

// IsStatus reports whether err is an APIError with the given status.
func IsStatus(err error, status int) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Status == status
}

func (c *Client) newRequest(ctx context.Context, method, path string, q url.Values, body io.Reader) (*http.Request, error) {
	u := c.BaseURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", c.UserAgent)
	if c.Token != nil {
		tok, err := c.Token(ctx)
		if err != nil {
			return nil, err
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	}
	return req, nil
}

func (c *Client) send(req *http.Request) (*http.Response, error) {
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		msg := strings.TrimSpace(string(b))
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(b, &e) == nil && e.Error != "" {
			msg = e.Error
		}
		if resp.StatusCode == http.StatusFound || resp.StatusCode == http.StatusSeeOther {
			msg = "redirected (to " + resp.Header.Get("Location") + "); is --server the API host, not the browser host behind SSO?"
		}
		return nil, &APIError{Status: resp.StatusCode, Message: msg, Body: b}
	}
	return resp, nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, q url.Values, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := c.newRequest(ctx, method, path, q, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.send(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// AuthConfig fetches the server's login settings (no auth needed).
func (c *Client) AuthConfig(ctx context.Context) (AuthConfig, error) {
	var out AuthConfig
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/api/v1/auth-config", nil)
	if err != nil {
		return out, err
	}
	req.Header.Set("User-Agent", c.UserAgent)
	resp, err := c.send(req)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	return out, json.NewDecoder(resp.Body).Decode(&out)
}

func (c *Client) Config(ctx context.Context) (ServerConfig, error) {
	var out ServerConfig
	return out, c.doJSON(ctx, http.MethodGet, "/api/v1/config", nil, nil, &out)
}

func (c *Client) Me(ctx context.Context) (map[string]string, error) {
	out := map[string]string{}
	return out, c.doJSON(ctx, http.MethodGet, "/api/v1/me", nil, nil, &out)
}

func (c *Client) Status(ctx context.Context) (Status, error) {
	var out Status
	return out, c.doJSON(ctx, http.MethodGet, "/api/v1/status", nil, nil, &out)
}

func (c *Client) Tree(ctx context.Context, dir string) (Tree, error) {
	var out Tree
	return out, c.doJSON(ctx, http.MethodGet, "/api/v1/tree", url.Values{"path": {dir}}, nil, &out)
}

func (c *Client) ListAlbums(ctx context.Context, prefix string) ([]Album, error) {
	var out struct {
		Albums []Album `json:"albums"`
	}
	return out.Albums, c.doJSON(ctx, http.MethodGet, "/api/v1/albums", url.Values{"prefix": {prefix}}, nil, &out)
}

// CreateAlbum creates an album (or returns the existing one).
func (c *Client) CreateAlbum(ctx context.Context, path, description string) (Album, bool, error) {
	var out struct {
		Album   Album `json:"album"`
		Created bool  `json:"created"`
	}
	err := c.doJSON(ctx, http.MethodPost, "/api/v1/albums", nil, map[string]string{"path": path, "description": description}, &out)
	return out.Album, out.Created, err
}

func (c *Client) LookupAlbum(ctx context.Context, path string) (Album, error) {
	var out Album
	return out, c.doJSON(ctx, http.MethodGet, "/api/v1/albums/lookup", url.Values{"path": {path}}, nil, &out)
}

func (c *Client) UpdateAlbum(ctx context.Context, id, description string) (Album, error) {
	var out Album
	return out, c.doJSON(ctx, http.MethodPatch, "/api/v1/albums/"+url.PathEscape(id), nil, map[string]string{"description": description}, &out)
}

func (c *Client) DeleteAlbum(ctx context.Context, id string) error {
	return c.doJSON(ctx, http.MethodDelete, "/api/v1/albums/"+url.PathEscape(id), nil, nil, nil)
}

func (c *Client) ListFiles(ctx context.Context, albumID, catalog, prefix string) ([]File, error) {
	var out struct {
		Files []File `json:"files"`
	}
	q := url.Values{"catalog": {catalog}, "prefix": {prefix}}
	return out.Files, c.doJSON(ctx, http.MethodGet, "/api/v1/albums/"+url.PathEscape(albumID)+"/files", q, nil, &out)
}

func (c *Client) Move(ctx context.Context, from, to string) (MoveResult, error) {
	var out MoveResult
	return out, c.doJSON(ctx, http.MethodPost, "/api/v1/move", nil, map[string]string{"from": from, "to": to}, &out)
}

func (c *Client) FilesByHash(ctx context.Context, sha string) ([]File, error) {
	var out struct {
		Files []File `json:"files"`
	}
	return out.Files, c.doJSON(ctx, http.MethodGet, "/api/v1/files/by-hash/"+url.PathEscape(sha), nil, nil, &out)
}

func (c *Client) GetFile(ctx context.Context, id string) (File, error) {
	var out File
	return out, c.doJSON(ctx, http.MethodGet, "/api/v1/files/"+url.PathEscape(id), nil, nil, &out)
}

func (c *Client) DeleteFile(ctx context.Context, id string) (File, error) {
	var out File
	return out, c.doJSON(ctx, http.MethodDelete, "/api/v1/files/"+url.PathEscape(id), nil, nil, &out)
}

func (c *Client) Admin(ctx context.Context, action string) (map[string]any, error) {
	out := map[string]any{}
	return out, c.doJSON(ctx, http.MethodPost, "/api/v1/admin/"+action, nil, nil, &out)
}

// VerifyAlbum streams per-file results to each and returns the summary.
func (c *Client) VerifyAlbum(ctx context.Context, albumID, catalog string, deep bool, each func(FileCheck)) (VerifySummary, error) {
	var sum VerifySummary
	q := url.Values{"catalog": {catalog}, "deep": {strconv.FormatBool(deep)}}
	req, err := c.newRequest(ctx, http.MethodPost, "/api/v1/albums/"+url.PathEscape(albumID)+"/verify", q, nil)
	if err != nil {
		return sum, err
	}
	resp, err := c.send(req)
	if err != nil {
		return sum, err
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	gotSummary := false
	for sc.Scan() {
		line := sc.Bytes()
		var probe struct {
			Summary *VerifySummary `json:"summary"`
		}
		if json.Unmarshal(line, &probe) == nil && probe.Summary != nil {
			sum, gotSummary = *probe.Summary, true
			continue
		}
		var fc FileCheck
		if err := json.Unmarshal(line, &fc); err != nil {
			return sum, fmt.Errorf("bad verify line: %w", err)
		}
		each(fc)
	}
	if err := sc.Err(); err != nil {
		return sum, err
	}
	if !gotSummary {
		return sum, errors.New("verification stream ended early")
	}
	return sum, nil
}

// Download writes a file's bytes to dest atomically, verifying the
// SHA-256 against the server's record. An existing dest with the right
// hash is left alone (returns skipped=true).
func (c *Client) Download(ctx context.Context, f File, dest string) (skipped bool, err error) {
	if got, err := HashFile(dest); err == nil && got == f.SHA256 {
		return true, nil
	}
	req, err := c.newRequest(ctx, http.MethodGet, "/api/v1/files/"+url.PathEscape(f.ID)+"/content", url.Values{"download": {"1"}}, nil)
	if err != nil {
		return false, err
	}
	resp, err := c.send(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".local-photo-*.part")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), resp.Body)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return false, err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != f.SHA256 || n != f.Size {
		return false, fmt.Errorf("downloaded bytes hash to %s (%d bytes), expected %s (%d bytes)", got, n, f.SHA256, f.Size)
	}
	if f.ModifiedAt != nil {
		_ = os.Chtimes(tmp.Name(), *f.ModifiedAt, *f.ModifiedAt)
	}
	return false, os.Rename(tmp.Name(), dest)
}

// HashFile returns the hex SHA-256 of a local file.
func HashFile(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// UploadOptions describes one file upload.
type UploadOptions struct {
	Album       string
	Catalog     string
	LocalPath   string
	RemotePath  string // path within the catalog
	Overwrite   bool
	CreateAlbum bool
	// ChunkBytes overrides the server's advertised chunk size.
	ChunkBytes int64
	// Progress is called with bytes sent so far.
	Progress func(sent, total int64)
	// Wait bounds how long to wait for the server to verify and archive.
	Wait time.Duration
}

// UploadResult is the final outcome of an upload.
type UploadResult struct {
	Album        string `json:"album"`
	Catalog      string `json:"catalog"`
	Path         string `json:"path"`
	LocalPath    string `json:"local_path"`
	SHA256       string `json:"sha256"`
	Size         int64  `json:"size"`
	Status       string `json:"status"` // uploaded, deduplicated, failed
	FileID       string `json:"file_id,omitempty"`
	UploadID     string `json:"upload_id,omitempty"`
	Error        string `json:"error,omitempty"`
	Deduplicated bool   `json:"deduplicated"`
}

const maxChunkRetries = 6

// UploadFile uploads a local file and waits until the server reports it
// verified in both the cache and the archive. Only then is the result's
// Status "uploaded" or "deduplicated"; anything else is an error.
func (c *Client) UploadFile(ctx context.Context, o UploadOptions) (UploadResult, error) {
	res := UploadResult{Album: o.Album, Catalog: o.Catalog, Path: o.RemotePath, LocalPath: o.LocalPath, Status: "failed"}
	fail := func(err error) (UploadResult, error) {
		res.Error = err.Error()
		return res, err
	}
	f, err := os.Open(o.LocalPath)
	if err != nil {
		return fail(err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return fail(err)
	}
	if !fi.Mode().IsRegular() {
		return fail(fmt.Errorf("%s is not a regular file", o.LocalPath))
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fail(err)
	}
	res.SHA256 = hex.EncodeToString(h.Sum(nil))
	res.Size = fi.Size()
	mtime := fi.ModTime().UTC()
	ct := mime.TypeByExtension(strings.ToLower(filepath.Ext(o.LocalPath)))

	var u Upload
	err = c.doJSON(ctx, http.MethodPost, "/api/v1/uploads", nil, UploadRequest{
		Album: o.Album, Catalog: o.Catalog, Path: o.RemotePath, SHA256: res.SHA256, Size: res.Size,
		ContentType: ct, ModifiedAt: &mtime, Overwrite: o.Overwrite, CreateAlbum: o.CreateAlbum,
	}, &u)
	if err != nil {
		return fail(err)
	}
	res.UploadID = u.ID

	if u.State == "receiving" {
		chunk := o.ChunkBytes
		if chunk <= 0 {
			chunk = 32 << 20
		}
		if u, err = c.sendChunks(ctx, f, u, chunk, o.Progress); err != nil {
			return fail(err)
		}
		if err := c.doJSON(ctx, http.MethodPost, "/api/v1/uploads/"+u.ID+"/complete", nil, nil, &u); err != nil {
			return fail(err)
		}
	}
	if u, err = c.waitUpload(ctx, u, o.Wait); err != nil {
		return fail(err)
	}
	if u.State != "committed" {
		msg := u.Error
		if msg == "" {
			msg = "upload ended in state " + u.State
		}
		return fail(errors.New(msg))
	}
	res.Status = "uploaded"
	res.Deduplicated = u.Deduplicated
	if u.Deduplicated {
		res.Status = "deduplicated"
	}
	if u.FileID != nil {
		res.FileID = *u.FileID
	}
	return res, nil
}

func (c *Client) sendChunks(ctx context.Context, f *os.File, u Upload, chunk int64, progress func(int64, int64)) (Upload, error) {
	retries := 0
	for u.Received < u.Size {
		n := min(chunk, u.Size-u.Received)
		next, err := c.putChunk(ctx, f, u, n)
		if err == nil {
			u, retries = next, 0
			if progress != nil {
				progress(u.Received, u.Size)
			}
			continue
		}
		if ctx.Err() != nil {
			return u, ctx.Err()
		}
		var ae *APIError
		if errors.As(err, &ae) && ae.Status != http.StatusConflict && ae.Status < 500 {
			return u, err // validation errors won't fix themselves
		}
		retries++
		if retries > maxChunkRetries {
			return u, fmt.Errorf("giving up after %d retries: %w", maxChunkRetries, err)
		}
		select {
		case <-time.After(time.Duration(1<<retries) * 500 * time.Millisecond):
		case <-ctx.Done():
			return u, ctx.Err()
		}
		// Resume from wherever the server got to.
		var cur Upload
		if gerr := c.doJSON(ctx, http.MethodGet, "/api/v1/uploads/"+u.ID, nil, nil, &cur); gerr == nil {
			if cur.State != "receiving" {
				return cur, fmt.Errorf("upload is %s: %s", cur.State, cur.Error)
			}
			u = cur
		}
	}
	return u, nil
}

func (c *Client) putChunk(ctx context.Context, f *os.File, u Upload, n int64) (Upload, error) {
	req, err := c.newRequest(ctx, http.MethodPatch, "/api/v1/uploads/"+u.ID, nil, io.NewSectionReader(f, u.Received, n))
	if err != nil {
		return u, err
	}
	req.ContentLength = n
	req.Header.Set("Content-Type", "application/offset+octet-stream")
	req.Header.Set("Upload-Offset", strconv.FormatInt(u.Received, 10))
	resp, err := c.send(req)
	if err != nil {
		return u, err
	}
	defer resp.Body.Close()
	var out Upload
	return out, json.NewDecoder(resp.Body).Decode(&out)
}

// waitUpload polls until the upload is final.
func (c *Client) waitUpload(ctx context.Context, u Upload, limit time.Duration) (Upload, error) {
	if limit <= 0 {
		limit = time.Hour
	}
	deadline := time.Now().Add(limit)
	delay := 250 * time.Millisecond
	for !u.Final() {
		if time.Now().After(deadline) {
			return u, fmt.Errorf("timed out waiting for the server to verify and archive (state %s, last error %q); re-run to resume",
				u.State, u.Error)
		}
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return u, ctx.Err()
		}
		delay = min(delay*2, 5*time.Second)
		var cur Upload
		if err := c.doJSON(ctx, http.MethodGet, "/api/v1/uploads/"+u.ID, nil, nil, &cur); err != nil {
			var ae *APIError
			if errors.As(err, &ae) && ae.Status < 500 {
				return u, err
			}
			continue // transient (network, 5xx): keep polling
		}
		u = cur
	}
	return u, nil
}
