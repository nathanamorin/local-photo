package main

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"

	"github.com/nathanamorin/local-photo/internal/catalog"
	"github.com/nathanamorin/local-photo/internal/client"
	"github.com/nathanamorin/local-photo/internal/paths"
)

// planItem is one local file mapped to its destination.
type planItem struct {
	Local   string `json:"local_path"`
	Catalog string `json:"catalog"`
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	Error   string `json:"error,omitempty"`
}

type planOptions struct {
	catalog       string // a catalog name, or "auto"
	prefix        string
	includeHidden bool
	catalogs      catalog.Set
}

// buildPlan maps local files and directories to (catalog, path) pairs.
// Directories keep their structure below the directory itself.
func buildPlan(args []string, o planOptions) ([]planItem, error) {
	prefix, err := paths.CleanOptional(o.prefix)
	if err != nil {
		return nil, withCode(exitUsage, fmt.Errorf("--prefix: %w", err))
	}
	if o.catalog != "auto" && !o.catalogs.Has(o.catalog) {
		return nil, withCode(exitUsage, fmt.Errorf("unknown catalog %q (server catalogs: %v, or \"auto\")", o.catalog, o.catalogs.Names))
	}
	hidden := func(name string) bool { return !o.includeHidden && strings.HasPrefix(name, ".") }
	type found struct{ local, rel string }
	var files []found
	for _, a := range args {
		fi, err := os.Stat(a)
		if err != nil {
			return nil, withCode(exitUsage, err)
		}
		if !fi.IsDir() {
			files = append(files, found{a, filepath.Base(a)})
			continue
		}
		err = filepath.WalkDir(a, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if p != a && hidden(d.Name()) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(a, p)
			if err != nil {
				return err
			}
			files = append(files, found{p, filepath.ToSlash(rel)})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}

	siblings := map[string][]string{}
	for _, f := range files {
		dir := filepath.Dir(f.local)
		siblings[dir] = append(siblings[dir], filepath.Base(f.local))
	}
	var plan []planItem
	seen := map[string]string{}
	for _, f := range files {
		it := planItem{Local: f.local}
		fi, err := os.Stat(f.local)
		if err != nil || !fi.Mode().IsRegular() {
			it.Error = "not a regular file"
			plan = append(plan, it)
			continue
		}
		it.Size = fi.Size()
		it.Path = f.rel
		if prefix != "" {
			it.Path = prefix + "/" + f.rel
		}
		if _, err := paths.Clean(it.Path); err != nil {
			it.Error = err.Error()
			plan = append(plan, it)
			continue
		}
		it.Catalog = o.catalog
		if o.catalog == "auto" {
			it.Catalog = o.catalogs.AutoWithSiblings(filepath.Base(f.local), siblings[filepath.Dir(f.local)])
			if it.Catalog == "" {
				it.Error = fmt.Sprintf("can't choose a catalog automatically (server catalogs %v); pass --catalog", o.catalogs.Names)
			}
		}
		key := it.Catalog + "/" + it.Path
		if prev, dup := seen[key]; dup && it.Error == "" {
			return nil, withCode(exitUsage, fmt.Errorf("%s and %s would both upload to %s", prev, f.local, key))
		}
		seen[key] = f.local
		plan = append(plan, it)
	}
	sort.SliceStable(plan, func(i, j int) bool { return plan[i].Local < plan[j].Local })
	return plan, nil
}

func serverCatalogs(ctx context.Context, c *client.Client) (catalog.Set, error) {
	sc, err := c.Config(ctx)
	if err != nil {
		return catalog.Set{}, err
	}
	return catalog.Set{Names: sc.Catalogs, View: sc.ViewCatalog}, nil
}

// meter prints aggregate transfer progress to stderr.
type meter struct {
	files, doneFiles int64
	total, done      atomic.Int64
	completed        atomic.Int64
	stop             chan struct{}
	wg               sync.WaitGroup
}

func startMeter(verb string, files int, total int64) *meter {
	m := &meter{files: int64(files), stop: make(chan struct{})}
	m.total.Store(total)
	if g.quiet || g.json {
		return m
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-m.stop:
				return
			case <-t.C:
				fmt.Fprintf(os.Stderr, "  … %s %d/%d files, %s / %s\n", verb, m.completed.Load(), m.files,
					humanBytes(m.done.Load()), humanBytes(m.total.Load()))
			}
		}
	}()
	return m
}

func (m *meter) close() { close(m.stop); m.wg.Wait() }

func uploadCmd() *cobra.Command {
	var o planOptions
	var create, overwrite, dryRun bool
	var jobs int
	var wait time.Duration
	cmd := &cobra.Command{
		Use:   "upload <album> <file | directory>...",
		Short: "Upload files; succeeds only once each is verified in the cache and the archive",
		Long: `Upload local files to an album. Directories are uploaded recursively, keeping
their structure; hidden files (.DS_Store, ...) are skipped unless
--include-hidden.

Catalog selection: --catalog auto (the default) puts camera RAW files (.CR3,
.NEF, .ARW, .DNG, ...) and their sidecars (IMG_1.CR3.xmp, or IMG_1.xmp next to
a RAW) in "raw" and everything else in "processed". Pass --catalog <name> to
put every file in one catalog.

A file reports "uploaded" (or "deduplicated", when the server already had
those exact bytes) only after the server has hashed it, written it to its
cache and archive, and verified both. Re-running the same command is safe:
files already present are skipped, interrupted uploads resume.

Exit code 4 if any file failed (see each result's error).`,
		Example: `  local-photo upload family/2026/july-4 ~/photos/july_4 --create
  local-photo upload work/headshots exports/*.jpg --catalog processed --json`,
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			if o.catalogs, err = serverCatalogs(ctx, c); err != nil {
				return err
			}
			album := strings.Trim(args[0], "/")
			if _, err := paths.Clean(album); err != nil {
				return withCode(exitUsage, fmt.Errorf("album: %w", err))
			}
			plan, err := buildPlan(args[1:], o)
			if err != nil {
				return err
			}
			if dryRun {
				out(map[string]any{"album": album, "plan": plan}, func(w io.Writer) {
					for _, it := range plan {
						if it.Error != "" {
							fmt.Fprintf(w, "SKIP  %s: %s\n", it.Local, it.Error)
							continue
						}
						fmt.Fprintf(w, "%-10s %s  <-  %s (%s)\n", it.Catalog, it.Path, it.Local, humanBytes(it.Size))
					}
				})
				return nil
			}
			if !create {
				if _, err := c.LookupAlbum(ctx, album); err != nil {
					if client.IsStatus(err, 404) {
						return withCode(exitUsage, fmt.Errorf("album %q doesn't exist; pass --create to create it", album))
					}
					return err
				}
			}

			var total int64
			for _, it := range plan {
				total += it.Size
			}
			m := startMeter("uploaded", len(plan), total)
			results := make([]client.UploadResult, len(plan))
			work := make(chan int)
			var wg sync.WaitGroup
			for w := 0; w < max(1, jobs); w++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for i := range work {
						it := plan[i]
						if it.Error != "" {
							results[i] = client.UploadResult{Album: album, Catalog: it.Catalog, Path: it.Path, LocalPath: it.Local,
								Status: "failed", Error: it.Error}
						} else {
							var last int64
							res, _ := c.UploadFile(ctx, client.UploadOptions{
								Album: album, Catalog: it.Catalog, LocalPath: it.Local, RemotePath: it.Path,
								Overwrite: overwrite, CreateAlbum: create, Wait: wait,
								Progress: func(sent, _ int64) { m.done.Add(sent - last); last = sent },
							})
							m.done.Add(it.Size - last)
							results[i] = res
						}
						m.completed.Add(1)
						r := results[i]
						switch r.Status {
						case "failed":
							progressf("failed       %s/%s  (%s): %s\n", r.Catalog, r.Path, r.LocalPath, r.Error)
						default:
							progressf("%-12s %s/%s  (%s)\n", r.Status, r.Catalog, r.Path, humanBytes(r.Size))
						}
					}
				}()
			}
		feed:
			for i := range plan {
				select {
				case work <- i:
				case <-ctx.Done():
					break feed
				}
			}
			close(work)
			wg.Wait()
			m.close()

			sum := map[string]int{"uploaded": 0, "deduplicated": 0, "failed": 0}
			for i, r := range results {
				if r.Status == "" { // never started (interrupted)
					results[i] = client.UploadResult{Album: album, Catalog: plan[i].Catalog, Path: plan[i].Path,
						LocalPath: plan[i].Local, Status: "failed", Error: "interrupted"}
				}
				sum[results[i].Status]++
			}
			out(map[string]any{"album": album, "results": results, "summary": sum}, func(w io.Writer) {
				fmt.Fprintf(w, "%d uploaded, %d already stored, %d failed (album %s)\n",
					sum["uploaded"], sum["deduplicated"], sum["failed"], album)
			})
			if sum["failed"] > 0 {
				return errPartial
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVarP(&o.catalog, "catalog", "c", "auto", `catalog for every file, or "auto" (RAW -> raw, others -> processed)`)
	f.StringVar(&o.prefix, "prefix", "", "directory inside the catalog to upload into")
	f.BoolVar(&o.includeHidden, "include-hidden", false, "include dotfiles")
	f.BoolVar(&create, "create", false, "create the album if it doesn't exist")
	f.BoolVar(&overwrite, "overwrite", false, "replace files that exist with different content (old versions stay archived)")
	f.BoolVar(&dryRun, "dry-run", false, "show what would be uploaded where, without uploading")
	f.IntVarP(&jobs, "jobs", "j", 4, "files to upload in parallel")
	f.DurationVar(&wait, "wait", time.Hour, "how long to wait per file for the server to verify and archive it")
	return cmd
}

func downloadCmd() *cobra.Command {
	var catalogName, prefix string
	var jobs int
	cmd := &cobra.Command{
		Use:   "download <album> [destination]",
		Short: "Download an album (or one catalog), verifying every file's SHA-256",
		Long: `Download an album's files into destination (default ./<album name>). With
--catalog the files go directly under destination; otherwise under
destination/<catalog>/. Files already present with the right hash are skipped.`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			album, err := c.LookupAlbum(ctx, args[0])
			if err != nil {
				return err
			}
			dest := album.Name
			if len(args) == 2 {
				dest = args[1]
			}
			files, err := c.ListFiles(ctx, album.ID, catalogName, prefix)
			if err != nil {
				return err
			}
			type result struct {
				Catalog string `json:"catalog"`
				Path    string `json:"path"`
				Local   string `json:"local_path"`
				SHA256  string `json:"sha256"`
				Status  string `json:"status"` // downloaded, skipped, failed
				Error   string `json:"error,omitempty"`
			}
			var total int64
			for _, f := range files {
				total += f.Size
			}
			m := startMeter("downloaded", len(files), total)
			results := make([]result, len(files))
			sem := make(chan struct{}, max(1, jobs))
			var wg sync.WaitGroup
			for i, f := range files {
				wg.Add(1)
				sem <- struct{}{}
				go func(i int, f client.File) {
					defer func() { <-sem; wg.Done() }()
					local := filepath.Join(dest, filepath.FromSlash(f.Path))
					if catalogName == "" {
						local = filepath.Join(dest, f.Catalog, filepath.FromSlash(f.Path))
					}
					r := result{Catalog: f.Catalog, Path: f.Path, Local: local, SHA256: f.SHA256, Status: "downloaded"}
					skipped, err := c.Download(ctx, f, local)
					switch {
					case err != nil:
						r.Status, r.Error = "failed", err.Error()
						progressf("failed      %s/%s: %v\n", f.Catalog, f.Path, err)
					case skipped:
						r.Status = "skipped"
					default:
						progressf("downloaded  %s/%s (%s)\n", f.Catalog, f.Path, humanBytes(f.Size))
					}
					m.done.Add(f.Size)
					m.completed.Add(1)
					results[i] = r
				}(i, f)
			}
			wg.Wait()
			m.close()
			sum := map[string]int{"downloaded": 0, "skipped": 0, "failed": 0}
			for _, r := range results {
				sum[r.Status]++
			}
			out(map[string]any{"album": album.Path, "destination": dest, "results": results, "summary": sum}, func(w io.Writer) {
				fmt.Fprintf(w, "%d downloaded, %d already present, %d failed -> %s\n", sum["downloaded"], sum["skipped"], sum["failed"], dest)
			})
			if sum["failed"] > 0 {
				return errPartial
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&catalogName, "catalog", "c", "", "only this catalog")
	cmd.Flags().StringVar(&prefix, "prefix", "", "only files under this directory of the catalog")
	cmd.Flags().IntVarP(&jobs, "jobs", "j", 4, "files to download in parallel")
	return cmd
}

func verifyCmd() *cobra.Command {
	var catalogName, local string
	var deep, includeHidden bool
	cmd := &cobra.Command{
		Use:   "verify <album>",
		Short: "Verify an album's files in the cache and archive (or compare a local directory)",
		Long: `Without --local, the server re-hashes every cached copy of the album's files
and checks each archived object (size, MD5, SHA-256 metadata; with --deep it
downloads and re-hashes it), repairing a bad copy from the good one.

With --local <dir>, local files are hashed and compared with what the server
has stored, using the same mapping as upload (so --catalog/--prefix should
match how they were uploaded). Use this before deleting the originals: every
file must be "stored".

Exit code 4 if anything is missing, different, or failed verification.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			album, err := c.LookupAlbum(ctx, args[0])
			if err != nil {
				return err
			}
			if local != "" {
				return verifyLocal(ctx, c, album, local, catalogName, includeHidden, cmd)
			}
			var checks []client.FileCheck
			sum, err := c.VerifyAlbum(ctx, album.ID, catalogName, deep, func(fc client.FileCheck) {
				checks = append(checks, fc)
				if !fc.OK {
					progressf("PROBLEM  %s/%s: cache %s, archive %s %s\n", fc.Catalog, fc.Path, fc.Cache, fc.Archive, fc.Detail)
				} else if fc.Cache == "repaired" || fc.Archive == "repaired" {
					progressf("repaired %s/%s: cache %s, archive %s\n", fc.Catalog, fc.Path, fc.Cache, fc.Archive)
				}
			})
			if err != nil {
				return err
			}
			out(map[string]any{"album": album.Path, "files": checks, "summary": sum}, func(w io.Writer) {
				if sum.OK {
					fmt.Fprintf(w, "OK: all %d files verified in the cache and the archive%s.\n", sum.Files, map[bool]string{true: " (deep)"}[sum.Deep])
				} else {
					fmt.Fprintf(w, "%d of %d files have problems. %s\n", sum.Problems, sum.Files, sum.Error)
				}
			})
			if !sum.OK {
				return errPartial
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&catalogName, "catalog", "c", "", `only this catalog (with --local: the catalog the files were uploaded to, default "auto")`)
	cmd.Flags().BoolVar(&deep, "deep", false, "download and re-hash archived objects too")
	cmd.Flags().StringVar(&local, "local", "", "compare this local directory with what the server has stored")
	cmd.Flags().BoolVar(&includeHidden, "include-hidden", false, "with --local: include dotfiles")
	cmd.Flags().String("prefix", "", "with --local: the --prefix used when uploading")
	return cmd
}

func verifyLocal(ctx context.Context, c *client.Client, album client.Album, dir, catalogName string, includeHidden bool, cmd *cobra.Command) error {
	cats, err := serverCatalogs(ctx, c)
	if err != nil {
		return err
	}
	if catalogName == "" {
		catalogName = "auto"
	}
	prefix, _ := cmd.Flags().GetString("prefix")
	plan, err := buildPlan([]string{dir}, planOptions{catalog: catalogName, prefix: prefix, includeHidden: includeHidden, catalogs: cats})
	if err != nil {
		return err
	}
	files, err := c.ListFiles(ctx, album.ID, "", "")
	if err != nil {
		return err
	}
	stored := map[string]client.File{}
	for _, f := range files {
		stored[f.Catalog+"/"+f.Path] = f
	}
	type result struct {
		Local   string `json:"local_path"`
		Catalog string `json:"catalog"`
		Path    string `json:"path"`
		SHA256  string `json:"sha256"`
		Status  string `json:"status"` // stored, missing, different, unarchived, error
		Detail  string `json:"detail,omitempty"`
	}
	var results []result
	bad := 0
	for _, it := range plan {
		r := result{Local: it.Local, Catalog: it.Catalog, Path: it.Path}
		if it.Error != "" {
			r.Status, r.Detail = "error", it.Error
		} else if sha, err := client.HashFile(it.Local); err != nil {
			r.Status, r.Detail = "error", err.Error()
		} else {
			r.SHA256 = sha
			f, ok := stored[it.Catalog+"/"+it.Path]
			switch {
			case !ok:
				r.Status = "missing"
			case f.SHA256 != sha:
				r.Status, r.Detail = "different", "server has sha256 "+f.SHA256
			case f.ArchiveState != "present":
				r.Status, r.Detail = "unarchived", "archive state "+f.ArchiveState
			default:
				r.Status = "stored"
			}
		}
		if r.Status != "stored" {
			bad++
			progressf("%-10s %s -> %s/%s %s\n", r.Status, r.Local, r.Catalog, r.Path, r.Detail)
		}
		results = append(results, r)
	}
	out(map[string]any{"album": album.Path, "local": dir, "results": results, "ok": bad == 0, "problems": bad}, func(w io.Writer) {
		if bad == 0 {
			fmt.Fprintf(w, "OK: all %d local files are stored and archived in %s.\n", len(results), album.Path)
		} else {
			fmt.Fprintf(w, "%d of %d local files are not safely stored in %s.\n", bad, len(results), album.Path)
		}
	})
	if bad > 0 {
		return errPartial
	}
	return nil
}
