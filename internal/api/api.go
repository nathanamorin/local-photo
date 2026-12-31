// Package api is local-photo's HTTP API. The same routes are mounted on
// both listeners; only the authentication middleware differs (see
// internal/auth).
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"

	"github.com/nathanamorin/local-photo/internal/auth"
	"github.com/nathanamorin/local-photo/internal/library"
	"github.com/nathanamorin/local-photo/internal/thumbs"
)

// ChunkBytes is the upload chunk size advertised to clients. It stays
// well under Cloudflare's 100 MB request body limit on the free plan.
const ChunkBytes = 32 << 20

// MaxChunkBytes is the largest chunk the server accepts in one request.
const MaxChunkBytes = 64 << 20

// Server holds the API's dependencies.
type Server struct {
	Lib     *library.Library
	Thumbs  *thumbs.Cache
	Version string
	// Background runs long admin tasks (e.g. a scrub) detached from the
	// request; defaults to a goroutine on context.Background().
	Background func(func(context.Context))
}

// NewEcho returns an Echo instance with the shared middleware.
func NewEcho() *echo.Echo {
	e := echo.New()
	e.HideBanner = true
	e.HidePort = true
	e.Use(middleware.Recover())
	e.Use(middleware.RequestLoggerWithConfig(middleware.RequestLoggerConfig{
		LogStatus: true, LogURI: true, LogMethod: true, LogLatency: true, LogError: true,
		Skipper: func(c echo.Context) bool { return c.Path() == "/healthz" },
		LogValuesFunc: func(c echo.Context, v middleware.RequestLoggerValues) error {
			attrs := []any{"method", v.Method, "uri", v.URI, "status", v.Status, "latency_ms", v.Latency.Milliseconds(), "user", auth.User(c)}
			if v.Error != nil {
				attrs = append(attrs, "err", v.Error.Error())
			}
			if v.Status >= 500 {
				slog.Error("request", attrs...)
			} else {
				slog.Debug("request", attrs...)
			}
			return nil
		},
	}))
	e.HTTPErrorHandler = func(err error, c echo.Context) {
		if c.Response().Committed {
			return
		}
		code := http.StatusInternalServerError
		msg := "internal error"
		var he *echo.HTTPError
		if errors.As(err, &he) {
			code = he.Code
			msg = fmt.Sprint(he.Message)
		}
		_ = c.JSON(code, map[string]string{"error": msg})
	}
	e.GET("/healthz", func(c echo.Context) error { return c.String(http.StatusOK, "ok") })
	return e
}

// Register mounts the API under /api/v1 with the given auth middleware.
func (s *Server) Register(e *echo.Echo, authn echo.MiddlewareFunc) {
	g := e.Group("/api/v1", authn)
	g.GET("/me", s.me)
	g.GET("/config", s.config)
	g.GET("/status", s.status)

	g.GET("/tree", s.tree)
	g.GET("/albums", s.listAlbums)
	g.POST("/albums", s.createAlbum)
	g.GET("/albums/lookup", s.lookupAlbum)
	g.GET("/albums/:id", s.getAlbum)
	g.PATCH("/albums/:id", s.updateAlbum)
	g.DELETE("/albums/:id", s.deleteAlbum)
	g.GET("/albums/:id/files", s.listFiles)
	g.POST("/albums/:id/verify", s.verifyAlbum)
	g.POST("/move", s.move)

	g.GET("/files/by-hash/:sha", s.filesByHash)
	g.GET("/files/:id", s.getFile)
	g.GET("/files/:id/content", s.fileContent)
	g.GET("/files/:id/thumbnail", s.fileThumbnail)
	g.DELETE("/files/:id", s.deleteFile)

	g.POST("/uploads", s.createUpload)
	g.GET("/uploads/:id", s.getUpload)
	g.PATCH("/uploads/:id", s.writeChunk)
	g.POST("/uploads/:id/complete", s.completeUpload)
	g.DELETE("/uploads/:id", s.abortUpload)

	g.POST("/admin/scrub", s.adminScrub)
	g.POST("/admin/reconcile-view", s.adminReconcile)
	g.POST("/admin/export-manifest", s.adminManifest)
}

// fail maps library errors to HTTP responses.
func fail(c echo.Context, err error) error {
	switch {
	case errors.Is(err, library.ErrNotFound):
		return c.JSON(http.StatusNotFound, map[string]string{"error": err.Error()})
	case errors.Is(err, library.ErrInvalid):
		return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
	case errors.Is(err, library.ErrConflict):
		return c.JSON(http.StatusConflict, map[string]string{"error": err.Error()})
	case errors.Is(err, context.Canceled):
		return nil
	}
	slog.Error("request failed", "method", c.Request().Method, "path", c.Path(), "err", err)
	return c.JSON(http.StatusInternalServerError, map[string]string{"error": "internal error"})
}

func paramID(c echo.Context, name string) (uuid.UUID, error) {
	id, err := uuid.Parse(c.Param(name))
	if err != nil {
		return id, fmt.Errorf("%w: %s must be a UUID", library.ErrInvalid, name)
	}
	return id, nil
}

func (s *Server) me(c echo.Context) error {
	return c.JSON(http.StatusOK, map[string]string{"user_id": auth.User(c), "email": c.Request().Header.Get(auth.EmailHeader)})
}

// ServerConfig is GET /api/v1/config.
type ServerConfig struct {
	Version      string   `json:"version"`
	Catalogs     []string `json:"catalogs"`
	ViewCatalog  string   `json:"view_catalog"`
	MaxFileBytes int64    `json:"max_file_bytes"`
	ChunkBytes   int64    `json:"chunk_bytes"`
}

func (s *Server) config(c echo.Context) error {
	cats := s.Lib.Catalogs()
	return c.JSON(http.StatusOK, ServerConfig{
		Version: s.Version, Catalogs: cats.Names, ViewCatalog: cats.View,
		MaxFileBytes: s.Lib.MaxFileBytes(), ChunkBytes: ChunkBytes,
	})
}

func (s *Server) status(c echo.Context) error {
	st, err := s.Lib.GetStatus(c.Request().Context())
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(http.StatusOK, st)
}

func (s *Server) tree(c echo.Context) error {
	t, err := s.Lib.ListTree(c.Request().Context(), c.QueryParam("path"))
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(http.StatusOK, t)
}

func (s *Server) listAlbums(c echo.Context) error {
	albums, err := s.Lib.ListAlbums(c.Request().Context(), c.QueryParam("prefix"))
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(http.StatusOK, map[string]any{"albums": albums})
}

type createAlbumReq struct {
	Path        string `json:"path"`
	Description string `json:"description"`
}

func (s *Server) createAlbum(c echo.Context) error {
	var req createAlbumReq
	if err := c.Bind(&req); err != nil {
		return fail(c, fmt.Errorf("%w: %v", library.ErrInvalid, err))
	}
	a, created, err := s.Lib.CreateAlbum(c.Request().Context(), req.Path, req.Description, auth.User(c))
	if err != nil {
		return fail(c, err)
	}
	code := http.StatusOK
	if created {
		code = http.StatusCreated
	}
	return c.JSON(code, map[string]any{"album": a, "created": created})
}

func (s *Server) lookupAlbum(c echo.Context) error {
	a, err := s.Lib.GetAlbumByPath(c.Request().Context(), c.QueryParam("path"))
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(http.StatusOK, a)
}

func (s *Server) getAlbum(c echo.Context) error {
	id, err := paramID(c, "id")
	if err != nil {
		return fail(c, err)
	}
	a, err := s.Lib.GetAlbum(c.Request().Context(), id)
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(http.StatusOK, a)
}

func (s *Server) updateAlbum(c echo.Context) error {
	id, err := paramID(c, "id")
	if err != nil {
		return fail(c, err)
	}
	var req struct {
		Description string `json:"description"`
	}
	if err := c.Bind(&req); err != nil {
		return fail(c, fmt.Errorf("%w: %v", library.ErrInvalid, err))
	}
	a, err := s.Lib.UpdateAlbum(c.Request().Context(), id, req.Description)
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(http.StatusOK, a)
}

func (s *Server) deleteAlbum(c echo.Context) error {
	id, err := paramID(c, "id")
	if err != nil {
		return fail(c, err)
	}
	if err := s.Lib.DeleteAlbum(c.Request().Context(), id); err != nil {
		return fail(c, err)
	}
	return c.NoContent(http.StatusNoContent)
}

func (s *Server) listFiles(c echo.Context) error {
	id, err := paramID(c, "id")
	if err != nil {
		return fail(c, err)
	}
	files, err := s.Lib.ListFiles(c.Request().Context(), id, c.QueryParam("catalog"), c.QueryParam("prefix"))
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(http.StatusOK, map[string]any{"files": files})
}

// verifyAlbum streams one JSON object per file (NDJSON) as it is checked,
// then a summary line {"summary": {...}}. Streaming keeps long deep
// verifications from hitting proxy response timeouts.
func (s *Server) verifyAlbum(c echo.Context) error {
	id, err := paramID(c, "id")
	if err != nil {
		return fail(c, err)
	}
	if _, err := s.Lib.GetAlbum(c.Request().Context(), id); err != nil {
		return fail(c, err)
	}
	deep := c.QueryParam("deep") == "true" || c.QueryParam("deep") == "1"
	w := c.Response()
	w.Header().Set(echo.HeaderContentType, "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	enc := json.NewEncoder(w)
	var total, bad int
	err = s.Lib.VerifyAlbum(c.Request().Context(), id, c.QueryParam("catalog"), deep, func(fc library.FileCheck) error {
		total++
		if !fc.OK {
			bad++
		}
		if err := enc.Encode(fc); err != nil {
			return err
		}
		w.Flush()
		return nil
	})
	summary := map[string]any{"files": total, "problems": bad, "deep": deep, "ok": bad == 0 && err == nil}
	if err != nil {
		summary["error"] = err.Error()
	}
	return enc.Encode(map[string]any{"summary": summary})
}

func (s *Server) move(c echo.Context) error {
	var req struct {
		From string `json:"from"`
		To   string `json:"to"`
	}
	if err := c.Bind(&req); err != nil {
		return fail(c, fmt.Errorf("%w: %v", library.ErrInvalid, err))
	}
	res, err := s.Lib.Move(c.Request().Context(), req.From, req.To)
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(http.StatusOK, res)
}

func (s *Server) filesByHash(c echo.Context) error {
	files, err := s.Lib.FindByHash(c.Request().Context(), strings.ToLower(c.Param("sha")))
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(http.StatusOK, map[string]any{"files": files})
}

func (s *Server) getFile(c echo.Context) error {
	id, err := paramID(c, "id")
	if err != nil {
		return fail(c, err)
	}
	f, err := s.Lib.GetFile(c.Request().Context(), id)
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(http.StatusOK, f)
}

// inlineSafe are content types served inline; everything else is a
// download, so uploaded HTML/SVG can never run as this origin.
func inlineSafe(ct string) bool {
	ct, _, _ = strings.Cut(strings.ToLower(ct), ";")
	switch ct {
	case "image/jpeg", "image/png", "image/gif", "image/webp", "image/avif", "image/heic", "image/heif",
		"image/tiff", "image/bmp", "video/mp4", "video/quicktime", "video/webm", "application/pdf":
		return true
	}
	return false
}

func (s *Server) fileContent(c echo.Context) error {
	id, err := paramID(c, "id")
	if err != nil {
		return fail(c, err)
	}
	ctx := c.Request().Context()
	f, err := s.Lib.GetFile(ctx, id)
	if err != nil {
		return fail(c, err)
	}
	r, err := s.Lib.Open(ctx, f)
	if err != nil {
		return fail(c, err)
	}
	defer r.Close()
	h := c.Response().Header()
	h.Set("X-Content-SHA256", f.SHA256)
	h.Set("ETag", `"`+f.SHA256+`"`)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	h.Set("Cache-Control", "private, max-age=31536000, immutable")
	ct := f.ContentType
	disp := "inline"
	if c.QueryParam("download") != "" || !inlineSafe(ct) {
		disp = "attachment"
		if !inlineSafe(ct) {
			ct = "application/octet-stream"
		}
	}
	h.Set(echo.HeaderContentType, ct)
	h.Set(echo.HeaderContentDisposition, mime.FormatMediaType(disp, map[string]string{"filename": f.Name}))
	http.ServeContent(c.Response(), c.Request(), f.Name, f.CreatedAt, r)
	return nil
}

func (s *Server) fileThumbnail(c echo.Context) error {
	id, err := paramID(c, "id")
	if err != nil {
		return fail(c, err)
	}
	ctx := c.Request().Context()
	f, err := s.Lib.GetFile(ctx, id)
	if err != nil {
		return fail(c, err)
	}
	size, _ := strconv.Atoi(c.QueryParam("size"))
	if size == 0 {
		size = 512
	}
	p, err := s.Thumbs.Get(f.SHA256, f.ContentType, size, func() (io.ReadSeekCloser, error) {
		return s.Lib.Open(ctx, f)
	})
	if errors.Is(err, thumbs.ErrUnsupported) {
		return c.JSON(http.StatusNotFound, map[string]string{"error": err.Error()})
	}
	if err != nil {
		return fail(c, err)
	}
	c.Response().Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	return c.File(p)
}

func (s *Server) deleteFile(c echo.Context) error {
	id, err := paramID(c, "id")
	if err != nil {
		return fail(c, err)
	}
	f, err := s.Lib.DeleteFile(c.Request().Context(), id, auth.User(c))
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(http.StatusOK, f)
}

func (s *Server) createUpload(c echo.Context) error {
	var req library.UploadRequest
	if err := c.Bind(&req); err != nil {
		return fail(c, fmt.Errorf("%w: %v", library.ErrInvalid, err))
	}
	u, err := s.Lib.CreateUpload(c.Request().Context(), req, auth.User(c))
	if err != nil {
		return fail(c, err)
	}
	code := http.StatusCreated
	if u.State == library.StateCommitted {
		code = http.StatusOK
	}
	return c.JSON(code, u)
}

func (s *Server) getUpload(c echo.Context) error {
	id, err := paramID(c, "id")
	if err != nil {
		return fail(c, err)
	}
	u, err := s.Lib.GetUpload(c.Request().Context(), id)
	if err != nil {
		return fail(c, err)
	}
	c.Response().Header().Set("Upload-Offset", strconv.FormatInt(u.Received, 10))
	return c.JSON(http.StatusOK, u)
}

// writeChunk appends the request body at the Upload-Offset header.
func (s *Server) writeChunk(c echo.Context) error {
	id, err := paramID(c, "id")
	if err != nil {
		return fail(c, err)
	}
	offset, err := strconv.ParseInt(c.Request().Header.Get("Upload-Offset"), 10, 64)
	if err != nil || offset < 0 {
		return fail(c, fmt.Errorf("%w: Upload-Offset header must be a non-negative integer", library.ErrInvalid))
	}
	body := http.MaxBytesReader(c.Response(), c.Request().Body, MaxChunkBytes)
	u, err := s.Lib.WriteChunk(c.Request().Context(), id, offset, body)
	c.Response().Header().Set("Upload-Offset", strconv.FormatInt(u.Received, 10))
	var mbe *http.MaxBytesError
	switch {
	case errors.Is(err, library.ErrOffset):
		return c.JSON(http.StatusConflict, map[string]any{"error": err.Error(), "upload": u})
	case errors.As(err, &mbe):
		return c.JSON(http.StatusRequestEntityTooLarge, map[string]any{
			"error": fmt.Sprintf("chunks are limited to %d bytes", MaxChunkBytes), "upload": u})
	case err != nil:
		return fail(c, err)
	}
	return c.JSON(http.StatusOK, u)
}

func (s *Server) completeUpload(c echo.Context) error {
	id, err := paramID(c, "id")
	if err != nil {
		return fail(c, err)
	}
	u, err := s.Lib.Complete(c.Request().Context(), id)
	if err != nil {
		return fail(c, err)
	}
	code := http.StatusAccepted
	if u.State == library.StateCommitted {
		code = http.StatusOK
	}
	return c.JSON(code, u)
}

func (s *Server) abortUpload(c echo.Context) error {
	id, err := paramID(c, "id")
	if err != nil {
		return fail(c, err)
	}
	u, err := s.Lib.Abort(c.Request().Context(), id)
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(http.StatusOK, u)
}

func (s *Server) background(f func(context.Context)) {
	if s.Background != nil {
		s.Background(f)
		return
	}
	go f(context.Background())
}

func (s *Server) adminScrub(c echo.Context) error {
	s.background(func(ctx context.Context) {
		start := time.Now()
		checked, bad, err := s.Lib.Scrub(ctx)
		slog.Info("manual scrub finished", "checked", checked, "problems", bad, "err", err, "duration", time.Since(start).String())
	})
	return c.JSON(http.StatusAccepted, map[string]string{"status": "scrub started; see /api/v1/status for results"})
}

func (s *Server) adminReconcile(c echo.Context) error {
	res, err := s.Lib.ReconcileView(c.Request().Context())
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(http.StatusOK, res)
}

func (s *Server) adminManifest(c echo.Context) error {
	n, err := s.Lib.ExportManifest(c.Request().Context())
	if err != nil {
		return fail(c, err)
	}
	return c.JSON(http.StatusOK, map[string]int{"files": n})
}
