package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/nathanamorin/local-photo/internal/client"
)

func tw(w io.Writer) *tabwriter.Writer { return tabwriter.NewWriter(w, 0, 0, 2, ' ', 0) }

func catalogSummary(a client.Album) string {
	names := make([]string, 0, len(a.Catalogs))
	for n := range a.Catalogs {
		names = append(names, n)
	}
	sort.Strings(names)
	var parts []string
	for _, n := range names {
		parts = append(parts, fmt.Sprintf("%d %s", a.Catalogs[n].Files, n))
	}
	if len(parts) == 0 {
		return "empty"
	}
	return strings.Join(parts, ", ")
}

func statusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show storage health: cache/archive state counts and recent integrity events",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient()
			if err != nil {
				return err
			}
			s, err := c.Status(cmd.Context())
			if err != nil {
				return err
			}
			out(s, func(w io.Writer) {
				fmt.Fprintf(w, "%d albums, %d unique blobs (%s)\n", s.Albums, s.Blobs, humanBytes(s.Bytes))
				for _, cat := range s.Catalogs {
					fmt.Fprintf(w, "  %-10s %d files\n", cat, s.Files[cat])
				}
				t := tw(w)
				fmt.Fprintln(t, "\nLOCATION\tSTATE\tBLOBS\tSIZE")
				for _, loc := range []struct {
					name string
					m    map[string]client.StateCount
				}{{"cache", s.Cache}, {"archive", s.Archive}} {
					for st, sc := range loc.m {
						fmt.Fprintf(t, "%s\t%s\t%d\t%s\n", loc.name, st, sc.Blobs, humanBytes(sc.Bytes))
					}
				}
				t.Flush()
				if len(s.Uploads) > 0 {
					fmt.Fprintf(w, "\nUploads in progress: %v\n", s.Uploads)
				}
				if len(s.RecentProblems) == 0 {
					fmt.Fprintln(w, "\nNo integrity events in the last 7 days.")
					return
				}
				fmt.Fprintf(w, "\n%d integrity events in the last 7 days:\n", len(s.RecentProblems))
				for _, e := range s.RecentProblems {
					fmt.Fprintf(w, "  %s  %-7s %-14s %s  %s\n", e.At.Local().Format("2006-01-02 15:04"), e.Target, e.Kind, e.SHA256[:12], e.Detail)
				}
			})
			return nil
		},
	}
}

func lsCmd() *cobra.Command {
	var catalog string
	cmd := &cobra.Command{
		Use:   "ls [directory | album]",
		Short: "List a directory's albums and subdirectories, or an album's files",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			p := ""
			if len(args) == 1 {
				p = strings.Trim(args[0], "/")
			}
			if p != "" {
				album, err := c.LookupAlbum(ctx, p)
				if err == nil {
					files, err := c.ListFiles(ctx, album.ID, catalog, "")
					if err != nil {
						return err
					}
					out(map[string]any{"album": album, "files": files}, func(w io.Writer) {
						fmt.Fprintf(w, "album %s (%s)\n", album.Path, catalogSummary(album))
						t := tw(w)
						fmt.Fprintln(t, "CATALOG\tPATH\tSIZE\tCACHE\tARCHIVE\tSHA256")
						for _, f := range files {
							fmt.Fprintf(t, "%s\t%s\t%s\t%s\t%s\t%s\n", f.Catalog, f.Path, humanBytes(f.Size), f.CacheState, f.ArchiveState, f.SHA256[:12])
						}
						t.Flush()
					})
					return nil
				}
				if !client.IsStatus(err, http.StatusNotFound) {
					return err
				}
			}
			tree, err := c.Tree(ctx, p)
			if client.IsStatus(err, http.StatusNotFound) {
				return fmt.Errorf("no album or directory at %q", p)
			}
			if err != nil {
				return err
			}
			out(tree, func(w io.Writer) {
				if len(tree.Directories) == 0 && len(tree.Albums) == 0 {
					fmt.Fprintln(w, "(no albums yet)")
				}
				for _, d := range tree.Directories {
					fmt.Fprintf(w, "%s/\t(%d albums)\n", d.Path, d.Albums)
				}
				for _, a := range tree.Albums {
					fmt.Fprintf(w, "%s\t%s\n", a.Path, catalogSummary(a))
				}
			})
			return nil
		},
	}
	cmd.Flags().StringVarP(&catalog, "catalog", "c", "", "only this catalog (when listing an album)")
	return cmd
}

func albumsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "albums", Short: "Create, list, describe and delete albums"}

	var prefix string
	list := &cobra.Command{
		Use:   "list",
		Short: "List all albums (optionally under a directory)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient()
			if err != nil {
				return err
			}
			albums, err := c.ListAlbums(cmd.Context(), prefix)
			if err != nil {
				return err
			}
			out(map[string]any{"albums": albums}, func(w io.Writer) {
				t := tw(w)
				fmt.Fprintln(t, "PATH\tFILES\tDESCRIPTION")
				for _, a := range albums {
					fmt.Fprintf(t, "%s\t%s\t%s\n", a.Path, catalogSummary(a), a.Description)
				}
				t.Flush()
			})
			return nil
		},
	}
	list.Flags().StringVar(&prefix, "prefix", "", "only albums under this directory")

	var description string
	create := &cobra.Command{
		Use:   "create <path>",
		Short: "Create an album (directories in the path are implied); no-op if it exists",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient()
			if err != nil {
				return err
			}
			a, created, err := c.CreateAlbum(cmd.Context(), args[0], description)
			if err != nil {
				return err
			}
			out(map[string]any{"album": a, "created": created}, func(w io.Writer) {
				if created {
					fmt.Fprintf(w, "Created album %s\n", a.Path)
				} else {
					fmt.Fprintf(w, "Album %s already exists\n", a.Path)
				}
			})
			return nil
		},
	}
	create.Flags().StringVarP(&description, "description", "d", "", "album description")

	show := &cobra.Command{
		Use:   "show <path>",
		Short: "Show an album and its catalog totals",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient()
			if err != nil {
				return err
			}
			a, err := c.LookupAlbum(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			out(a, func(w io.Writer) {
				fmt.Fprintf(w, "Album:       %s\nID:          %s\nDescription: %s\nCreated:     %s by %s\n",
					a.Path, a.ID, a.Description, a.CreatedAt.Local().Format("2006-01-02 15:04"), a.CreatedBy)
				for n, s := range a.Catalogs {
					fmt.Fprintf(w, "  %-10s %d files, %s\n", n, s.Files, humanBytes(s.Bytes))
				}
			})
			return nil
		},
	}

	describe := &cobra.Command{
		Use:   "describe <path> <description>",
		Short: "Set an album's description",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient()
			if err != nil {
				return err
			}
			a, err := c.LookupAlbum(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			a, err = c.UpdateAlbum(cmd.Context(), a.ID, args[1])
			if err != nil {
				return err
			}
			out(a, func(w io.Writer) { fmt.Fprintf(w, "Updated %s\n", a.Path) })
			return nil
		},
	}

	del := &cobra.Command{
		Use:   "delete <path>",
		Short: "Delete an empty album (delete its files first; archived data is kept)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient()
			if err != nil {
				return err
			}
			a, err := c.LookupAlbum(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if err := c.DeleteAlbum(cmd.Context(), a.ID); err != nil {
				return err
			}
			out(map[string]any{"deleted": a.Path}, func(w io.Writer) { fmt.Fprintf(w, "Deleted album %s\n", a.Path) })
			return nil
		},
	}
	cmd.AddCommand(list, create, show, describe, del)
	return cmd
}

func mvCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "mv <from> <to>",
		Short: "Rename an album, or move a whole directory of albums",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient()
			if err != nil {
				return err
			}
			res, err := c.Move(cmd.Context(), args[0], args[1])
			if err != nil {
				return err
			}
			out(res, func(w io.Writer) {
				for _, m := range res.Moved {
					fmt.Fprintf(w, "%s -> %s\n", m.From, m.To)
				}
			})
			return nil
		},
	}
}

func rmCmd() *cobra.Command {
	var catalog string
	cmd := &cobra.Command{
		Use:   "rm <album> <path>... --catalog <catalog>",
		Short: "Delete files from an album catalog (their bytes stay in the archive)",
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if catalog == "" {
				return withCode(exitUsage, errors.New("--catalog is required"))
			}
			c, err := newClient()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			album, err := c.LookupAlbum(ctx, args[0])
			if err != nil {
				return err
			}
			files, err := c.ListFiles(ctx, album.ID, catalog, "")
			if err != nil {
				return err
			}
			byPath := map[string]client.File{}
			for _, f := range files {
				byPath[f.Path] = f
			}
			var results []map[string]string
			failed := false
			for _, p := range args[1:] {
				p = strings.Trim(p, "/")
				f, ok := byPath[p]
				if !ok {
					failed = true
					results = append(results, map[string]string{"path": p, "status": "not_found"})
					continue
				}
				if _, err := c.DeleteFile(ctx, f.ID); err != nil {
					failed = true
					results = append(results, map[string]string{"path": p, "status": "failed", "error": err.Error()})
					continue
				}
				results = append(results, map[string]string{"path": p, "status": "deleted", "sha256": f.SHA256})
			}
			out(map[string]any{"results": results}, func(w io.Writer) {
				for _, r := range results {
					fmt.Fprintf(w, "%-9s %s %s\n", r["status"], r["path"], r["error"])
				}
			})
			if failed {
				return errPartial
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&catalog, "catalog", "c", "", "catalog the files are in (required)")
	return cmd
}

func findCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "find <sha256 | local file>...",
		Short: "Find where content is stored (is this local file already safely archived?)",
		Long: `For each argument (a SHA-256 or a local file, which is hashed), list every album
file with exactly that content and whether it is verified in the cache and
the archive. Exit code 4 if any argument isn't stored anywhere.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient()
			if err != nil {
				return err
			}
			type result struct {
				Input   string        `json:"input"`
				SHA256  string        `json:"sha256"`
				Stored  bool          `json:"stored"`
				Matches []client.File `json:"matches"`
			}
			var results []result
			missing := false
			for _, a := range args {
				sha := strings.ToLower(a)
				if _, err := os.Stat(a); err == nil {
					if sha, err = client.HashFile(a); err != nil {
						return err
					}
				}
				files, err := c.FilesByHash(cmd.Context(), sha)
				if err != nil {
					return err
				}
				stored := false
				for _, f := range files {
					if f.ArchiveState == "present" {
						stored = true
					}
				}
				if !stored {
					missing = true
				}
				results = append(results, result{Input: a, SHA256: sha, Stored: stored, Matches: files})
			}
			out(map[string]any{"results": results}, func(w io.Writer) {
				for _, r := range results {
					if len(r.Matches) == 0 {
						fmt.Fprintf(w, "%s: not stored\n", r.Input)
						continue
					}
					fmt.Fprintf(w, "%s:\n", r.Input)
					for _, f := range r.Matches {
						fmt.Fprintf(w, "  %s/%s/%s  (cache %s, archive %s)\n", f.AlbumPath, f.Catalog, f.Path, f.CacheState, f.ArchiveState)
					}
				}
			})
			if missing {
				return errPartial
			}
			return nil
		},
	}
}

func adminCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "admin", Short: "Maintenance: scrub, rebuild the view, export the manifest"}
	for _, a := range []struct{ use, action, short string }{
		{"scrub", "scrub", "Start a scrub pass now (re-verify and repair cache and archive copies)"},
		{"reconcile-view", "reconcile-view", "Rebuild the symlinked processed view from the database"},
		{"export-manifest", "export-manifest", "Write the library manifest to the archive now"},
	} {
		a := a
		cmd.AddCommand(&cobra.Command{
			Use: a.use, Short: a.short, Args: cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				c, err := newClient()
				if err != nil {
					return err
				}
				res, err := c.Admin(cmd.Context(), a.action)
				if err != nil {
					return err
				}
				out(res, func(w io.Writer) { fmt.Fprintln(w, res) })
				return nil
			},
		})
	}
	return cmd
}
