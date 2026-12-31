// Command local-photo is the CLI for a local-photo server: SSO login,
// albums and directories, verified uploads and downloads, and integrity
// checks. It is designed to be driven by people and by other tools (AI
// agents included): every command supports --json, writes human-facing
// progress to stderr only, and uses distinct exit codes.
//
// Exit codes: 0 ok, 1 error, 2 usage, 3 login required, 4 partial failure
// (some files failed or failed verification).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/nathanamorin/local-photo/internal/cliauth"
	"github.com/nathanamorin/local-photo/internal/client"
)

var version = "dev"

const (
	exitOK      = 0
	exitError   = 1
	exitUsage   = 2
	exitAuth    = 3
	exitPartial = 4
)

// exitError carries a specific exit code.
type codeError struct {
	code int
	err  error
}

func (e codeError) Error() string { return e.err.Error() }
func (e codeError) Unwrap() error { return e.err }

func withCode(code int, err error) error { return codeError{code, err} }

// errPartial reports that some items failed; details were already printed.
var errPartial = errors.New("some files failed")

type globals struct {
	server string
	json   bool
	quiet  bool
}

var g globals

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	root := newRoot()
	err := root.ExecuteContext(ctx)
	os.Exit(report(err))
}

func report(err error) int {
	if err == nil {
		return exitOK
	}
	code := exitError
	var ce codeError
	switch {
	case errors.As(err, &ce):
		code = ce.code
	case errors.Is(err, cliauth.ErrLoginRequired) || client.IsAuth(err):
		code = exitAuth
	case errors.Is(err, errPartial):
		code = exitPartial
	}
	if code == exitAuth && !errors.Is(err, cliauth.ErrLoginRequired) {
		err = fmt.Errorf("%w (%v)", cliauth.ErrLoginRequired, err)
	}
	if g.json {
		kind := map[int]string{exitError: "error", exitUsage: "usage", exitAuth: "login_required", exitPartial: "partial_failure"}[code]
		_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"error": err.Error(), "kind": kind, "exit_code": code})
	}
	if !errors.Is(err, errPartial) || !g.json {
		fmt.Fprintln(os.Stderr, "error:", err)
	}
	return code
}

func newRoot() *cobra.Command {
	root := &cobra.Command{
		Use:   "local-photo",
		Short: "Store and retrieve raw and processed photos on a local-photo server",
		Long: `local-photo stores photos in albums (organized in directories), each with
catalogs (by default "raw" and "processed"). An upload only succeeds once the
server has verified the file's SHA-256 in both its local cache and its archive
object store.

Start with:  local-photo login --server https://photo-api.example.com

Every command accepts --json for machine-readable output. Exit codes:
0 ok, 1 error, 2 usage, 3 login required, 4 some files failed.`,
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.PersistentFlags().StringVar(&g.server, "server", "", "server API URL (default: from `local-photo login`, or $LOCAL_PHOTO_SERVER)")
	root.PersistentFlags().BoolVar(&g.json, "json", os.Getenv("LOCAL_PHOTO_JSON") == "1", "machine-readable JSON output ($LOCAL_PHOTO_JSON=1)")
	root.PersistentFlags().BoolVarP(&g.quiet, "quiet", "q", false, "no progress output on stderr")
	root.SetFlagErrorFunc(func(_ *cobra.Command, err error) error { return withCode(exitUsage, err) })

	root.AddCommand(loginCmd(), logoutCmd(), whoamiCmd(), configCmd(), statusCmd(),
		lsCmd(), albumsCmd(), mvCmd(), rmCmd(), findCmd(),
		uploadCmd(), downloadCmd(), verifyCmd(), adminCmd())
	return root
}

// serverURL resolves the server: --server, $LOCAL_PHOTO_SERVER, config.
func serverURL() (string, error) {
	if g.server != "" {
		return strings.TrimSuffix(g.server, "/"), nil
	}
	if s := os.Getenv("LOCAL_PHOTO_SERVER"); s != "" {
		return strings.TrimSuffix(s, "/"), nil
	}
	cfg, err := cliauth.LoadConfig()
	if err != nil {
		return "", err
	}
	if cfg.Server == "" {
		return "", withCode(exitUsage, errors.New("no server configured: run `local-photo login --server <url>` or pass --server"))
	}
	return cfg.Server, nil
}

func newClient() (*client.Client, error) {
	s, err := serverURL()
	if err != nil {
		return nil, err
	}
	c := client.New(s, cliauth.TokenSource(s))
	c.UserAgent = "local-photo-cli/" + version
	return c, nil
}

// out prints v as JSON (--json) or calls human to render it.
func out(v any, human func(w io.Writer)) {
	if g.json {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(v)
		return
	}
	human(os.Stdout)
}

// progressf writes human progress to stderr unless --quiet or --json.
func progressf(format string, a ...any) {
	if g.quiet || g.json {
		return
	}
	fmt.Fprintf(os.Stderr, format, a...)
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
