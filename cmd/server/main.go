// Command server runs local-photo: a self-hosted store for raw and
// processed photos, with a local file cache, an S3-compatible archive,
// PostgreSQL metadata and a symlinked view of the processed catalog.
//
// It serves three listeners:
//
//	LOCAL_PHOTO_ADDR         :8080  web UI + API, behind the SSO gate (trusts X-Auth-Request-User)
//	LOCAL_PHOTO_API_ADDR     :8081  API for the CLI (verifies OIDC bearer tokens)
//	LOCAL_PHOTO_METRICS_ADDR :9090  /metrics and /healthz (cluster-internal)
//
// Configuration (environment variables):
//
//	LOCAL_PHOTO_DB_DSN                PostgreSQL connection string (required)
//	LOCAL_PHOTO_DB_MAX_CONNS          default 20
//	LOCAL_PHOTO_DATA_DIR              default /data; holds cache/, staging/, view/, thumbs/
//	LOCAL_PHOTO_VIEW_DIR              default <data>/view; the symlinked processed tree
//	LOCAL_PHOTO_CATALOGS              default raw,processed
//	LOCAL_PHOTO_VIEW_CATALOG          default processed ("none" disables the view)
//	LOCAL_PHOTO_ARCHIVE               s3 (default) or memory (development only)
//	LOCAL_PHOTO_ARCHIVE_ENDPOINT      e.g. s3.us-west-002.backblazeb2.com, or s3:8333 in docker compose
//	LOCAL_PHOTO_ARCHIVE_INSECURE      true to use plain HTTP (local development)
//	LOCAL_PHOTO_ARCHIVE_REGION        optional
//	LOCAL_PHOTO_ARCHIVE_BUCKET        bucket name (required for s3)
//	LOCAL_PHOTO_ARCHIVE_PREFIX        default local-photo/archive
//	LOCAL_PHOTO_ARCHIVE_ACCESS_KEY    access key ID
//	LOCAL_PHOTO_ARCHIVE_SECRET_KEY    secret key
//	LOCAL_PHOTO_ARCHIVE_DEEP_VERIFY   true: re-download and re-hash every object after upload
//	LOCAL_PHOTO_ARCHIVE_CREATE_BUCKET true: create the bucket if missing (local development)
//	LOCAL_PHOTO_OIDC_ISSUER           e.g. https://id.example.com (required unless LOCAL_PHOTO_DEV_USER)
//	LOCAL_PHOTO_OIDC_RESOURCE         API resource URL = expected token audience
//	LOCAL_PHOTO_OIDC_CLIENT_ID        public OIDC client the CLI logs in with (advertised)
//	LOCAL_PHOTO_OIDC_SCOPES           default "openid profile email offline_access"
//	LOCAL_PHOTO_OIDC_JWKS_URL         default <issuer>/.well-known/jwks.json
//	LOCAL_PHOTO_CACHE_MAX_BYTES       evict archived non-view blobs above this (0 = never; default)
//	LOCAL_PHOTO_MAX_FILE_BYTES        default 53687091200 (50 GiB)
//	LOCAL_PHOTO_SCRUB_INTERVAL        default 1h
//	LOCAL_PHOTO_CACHE_REVERIFY        default 720h; re-hash each cached blob this often
//	LOCAL_PHOTO_ARCHIVE_REVERIFY      default 720h; re-check each archived object this often
//	LOCAL_PHOTO_SCRUB_DEEP            true: scrubs re-download archived objects
//	LOCAL_PHOTO_SCRUB_BYTES_PER_RUN   default 53687091200 (50 GiB)
//	LOCAL_PHOTO_UPLOAD_EXPIRY         default 48h
//	LOCAL_PHOTO_FINALIZE_WORKERS      default 4
//	LOCAL_PHOTO_DEV_USER              local development only: user for requests without SSO/token
//	LOCAL_PHOTO_LOG_LEVEL             debug, info (default), warn, error
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/nathanamorin/local-photo/internal/api"
	"github.com/nathanamorin/local-photo/internal/archive"
	"github.com/nathanamorin/local-photo/internal/auth"
	"github.com/nathanamorin/local-photo/internal/cache"
	"github.com/nathanamorin/local-photo/internal/catalog"
	"github.com/nathanamorin/local-photo/internal/db"
	"github.com/nathanamorin/local-photo/internal/library"
	"github.com/nathanamorin/local-photo/internal/thumbs"
	"github.com/nathanamorin/local-photo/internal/view"
	"github.com/nathanamorin/local-photo/web"
)

var version = "dev"

func env(key, def string) string {
	if v := strings.TrimSpace(os.Getenv("LOCAL_PHOTO_" + key)); v != "" {
		return v
	}
	return def
}

func envInt(key string, def int64) (int64, error) {
	v := env(key, "")
	if v == "" {
		return def, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("LOCAL_PHOTO_%s: %w", key, err)
	}
	return n, nil
}

func envDur(key string, def time.Duration) (time.Duration, error) {
	v := env(key, "")
	if v == "" {
		return def, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("LOCAL_PHOTO_%s: %w", key, err)
	}
	return d, nil
}

func envBool(key string) bool {
	b, _ := strconv.ParseBool(env(key, "false"))
	return b
}

func main() {
	var level slog.Level
	if err := level.UnmarshalText([]byte(env("LOG_LEVEL", "info"))); err != nil {
		level = slog.LevelInfo
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level})))
	if err := run(); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	dsn := env("DB_DSN", "")
	if dsn == "" {
		return errors.New("LOCAL_PHOTO_DB_DSN is required")
	}
	maxConns, err := envInt("DB_MAX_CONNS", 20)
	if err != nil {
		return err
	}
	viewCat := env("VIEW_CATALOG", catalog.Processed)
	if viewCat == "none" {
		viewCat = ""
	}
	cats, err := catalog.Parse(env("CATALOGS", ""), viewCat)
	if err != nil {
		return err
	}

	dataDir := env("DATA_DIR", "/data")
	c, err := cache.New(filepath.Join(dataDir, "cache"), filepath.Join(dataDir, "staging"))
	if err != nil {
		return err
	}
	var v *view.View
	if cats.View != "" {
		if v, err = view.New(env("VIEW_DIR", filepath.Join(dataDir, "view")), c.Path); err != nil {
			return err
		}
	}
	th, err := thumbs.New(filepath.Join(dataDir, "thumbs"), 2)
	if err != nil {
		return err
	}

	var store archive.Store
	switch env("ARCHIVE", "s3") {
	case "memory":
		slog.Warn("LOCAL_PHOTO_ARCHIVE=memory: archived data is lost on restart. Never use this in a deployment.")
		store = archive.NewMemory()
	case "s3":
		s3, err := archive.NewS3(archive.S3Config{
			Endpoint: env("ARCHIVE_ENDPOINT", ""), UseSSL: !envBool("ARCHIVE_INSECURE"), Region: env("ARCHIVE_REGION", ""),
			Bucket: env("ARCHIVE_BUCKET", ""), Prefix: env("ARCHIVE_PREFIX", "local-photo/archive"),
			AccessKey: env("ARCHIVE_ACCESS_KEY", ""), SecretKey: env("ARCHIVE_SECRET_KEY", ""),
		})
		if err != nil {
			return err
		}
		checkCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err = s3.CheckBucket(checkCtx, envBool("ARCHIVE_CREATE_BUCKET"))
		cancel()
		if err != nil {
			// Not fatal: uploads retry until the archive is reachable, and
			// nothing is reported as stored until it is.
			slog.Error("archive bucket check failed; uploads will not commit until it is reachable", "err", err)
		}
		store = s3
	default:
		return fmt.Errorf("LOCAL_PHOTO_ARCHIVE must be s3 or memory")
	}

	pool, err := db.Open(ctx, dsn, int32(maxConns))
	if err != nil {
		return err
	}
	defer pool.Close()

	var lcfg library.Config
	lcfg.Catalogs = cats
	lcfg.DeepVerifyArchive = envBool("ARCHIVE_DEEP_VERIFY")
	lcfg.DeepScrubArchive = envBool("SCRUB_DEEP")
	if lcfg.CacheMaxBytes, err = envInt("CACHE_MAX_BYTES", 0); err != nil {
		return err
	}
	if lcfg.MaxFileBytes, err = envInt("MAX_FILE_BYTES", 50<<30); err != nil {
		return err
	}
	if lcfg.ScrubBytesPerRun, err = envInt("SCRUB_BYTES_PER_RUN", 50<<30); err != nil {
		return err
	}
	workers, err := envInt("FINALIZE_WORKERS", 4)
	if err != nil {
		return err
	}
	lcfg.FinalizeWorkers = int(workers)
	if lcfg.CacheReverify, err = envDur("CACHE_REVERIFY", 720*time.Hour); err != nil {
		return err
	}
	if lcfg.ArchiveReverify, err = envDur("ARCHIVE_REVERIFY", 720*time.Hour); err != nil {
		return err
	}
	if lcfg.UploadExpiry, err = envDur("UPLOAD_EXPIRY", 48*time.Hour); err != nil {
		return err
	}
	scrubEvery, err := envDur("SCRUB_INTERVAL", time.Hour)
	if err != nil {
		return err
	}

	devUser := env("DEV_USER", "")
	if devUser != "" {
		slog.Warn("LOCAL_PHOTO_DEV_USER is set: requests without SSO/token are treated as this user. Never use this in a deployment.", "user", devUser)
	}
	bearer, err := auth.NewBearer(auth.OIDCConfig{
		Issuer: env("OIDC_ISSUER", ""), JWKSURL: env("OIDC_JWKS_URL", ""), Resource: env("OIDC_RESOURCE", ""),
		ClientID: env("OIDC_CLIENT_ID", ""), Scopes: strings.Fields(env("OIDC_SCOPES", "openid profile email offline_access")),
		DevUser: devUser,
	})
	if err != nil {
		return err
	}

	lib := library.New(pool, c, store, v, lcfg)
	lib.Start(ctx)
	go lib.RunMaintenance(ctx, scrubEvery)

	srv := &api.Server{Lib: lib, Thumbs: th, Version: version, Background: func(f func(context.Context)) { go f(ctx) }}

	webE := api.NewEcho()
	srv.Register(webE, auth.Header(devUser))
	web.Register(webE)

	apiE := api.NewEcho()
	bearer.Register(apiE)
	srv.Register(apiE, bearer.Middleware)

	metricsMux := http.NewServeMux()
	metricsMux.Handle("/metrics", promhttp.Handler())
	metricsMux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		pctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if err := pool.Ping(pctx); err != nil {
			http.Error(w, "database unreachable", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok"))
	})

	servers := []*http.Server{
		newServer(env("ADDR", ":8080"), webE),
		newServer(env("API_ADDR", ":8081"), apiE),
		newServer(env("METRICS_ADDR", ":9090"), metricsMux),
	}
	errCh := make(chan error, len(servers))
	for _, s := range servers {
		go func(s *http.Server) {
			slog.Info("listening", "addr", s.Addr)
			if err := s.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			}
		}(s)
	}
	slog.Info("local-photo started", "version", version, "catalogs", cats.Names, "view_catalog", cats.View, "data_dir", dataDir)

	select {
	case err = <-errCh:
	case <-ctx.Done():
	}
	slog.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	for _, s := range servers {
		_ = s.Shutdown(shutdownCtx)
	}
	stop()
	lib.Wait()
	return err
}

func newServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 15 * time.Second,
		// Chunks are at most 64 MiB; allow slow uplinks. Downloads of large
		// RAW files can take a while too, so no write timeout.
		ReadTimeout: 15 * time.Minute,
		IdleTimeout: 2 * time.Minute,
	}
}
