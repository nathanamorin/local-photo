package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/nathanamorin/local-photo/internal/cliauth"
)

func loginCmd() *cobra.Command {
	var device, noBrowser bool
	var port int
	var clientID string
	cmd := &cobra.Command{
		Use:   "login",
		Short: "Sign in with SSO (browser, or --device for headless use)",
		Long: `Sign in to the server's identity provider (Pocket ID) and store a session
in ~/.config/local-photo (mode 0600). Sessions refresh automatically.

The browser flow opens the IdP's login page and receives the result on
http://127.0.0.1:38751/callback. On a machine without a browser - or when
another program (such as an AI agent) is running the CLI for you - use
--device: it prints a URL and code to approve from any device.

For non-interactive use you can instead export LOCAL_PHOTO_TOKEN with an
access token for the server's API resource.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s := g.server
			if s == "" {
				s = os.Getenv("LOCAL_PHOTO_SERVER")
			}
			if s == "" {
				if cfg, _ := cliauth.LoadConfig(); cfg.Server != "" {
					s = cfg.Server
				}
			}
			if s == "" {
				return withCode(exitUsage, errors.New("pass --server <API URL> (e.g. https://photo-api.example.com)"))
			}
			creds, _, err := cliauth.Login(cmd.Context(), cliauth.LoginOptions{
				Server: s, ClientID: clientID, Device: device, NoBrowser: noBrowser, Port: port, Prompt: os.Stderr,
			})
			if err != nil {
				return err
			}
			g.server = creds.Server
			c, err := newClient()
			if err != nil {
				return err
			}
			me, err := c.Me(cmd.Context())
			if err != nil {
				return fmt.Errorf("signed in, but the server rejected the token: %w", err)
			}
			res := map[string]any{"server": creds.Server, "user_id": me["user_id"], "expires_at": creds.Expiry,
				"refreshable": creds.RefreshToken != ""}
			out(res, func(w io.Writer) {
				fmt.Fprintf(w, "Signed in to %s as %s.\n", creds.Server, me["user_id"])
				if creds.RefreshToken == "" {
					fmt.Fprintf(w, "Note: no refresh token was issued; you'll need to log in again after %s.\n", creds.Expiry.Local().Format(time.Kitchen))
				}
			})
			return nil
		},
	}
	cmd.Flags().BoolVar(&device, "device", false, "use the device authorization flow (prints a URL and code)")
	cmd.Flags().BoolVar(&noBrowser, "no-browser", false, "print the login URL instead of opening a browser")
	cmd.Flags().IntVar(&port, "port", cliauth.DefaultCallbackPort, "loopback port for the browser callback")
	cmd.Flags().StringVar(&clientID, "client-id", "", "override the OIDC client ID the server advertises")
	return cmd
}

func logoutCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "logout",
		Short: "Delete the stored session",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			if err := cliauth.Logout(); err != nil {
				return err
			}
			out(map[string]bool{"logged_out": true}, func(w io.Writer) { fmt.Fprintln(w, "Logged out.") })
			return nil
		},
	}
}

func whoamiCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "whoami",
		Short: "Show the signed-in user and server",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient()
			if err != nil {
				return err
			}
			me, err := c.Me(cmd.Context())
			if err != nil {
				return err
			}
			me["server"] = c.BaseURL
			out(me, func(w io.Writer) { fmt.Fprintf(w, "%s on %s\n", me["user_id"], c.BaseURL) })
			return nil
		},
	}
}

func configCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "config",
		Short: "Show CLI and server configuration (catalogs, limits)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			local, err := cliauth.LoadConfig()
			if err != nil {
				return err
			}
			dir, _ := cliauth.Dir()
			c, err := newClient()
			if err != nil {
				return err
			}
			sc, err := c.Config(cmd.Context())
			if err != nil {
				return err
			}
			res := map[string]any{"config_dir": dir, "cli": local, "server": sc}
			out(res, func(w io.Writer) {
				fmt.Fprintf(w, "Server:        %s (version %s)\n", c.BaseURL, sc.Version)
				fmt.Fprintf(w, "Catalogs:      %v\n", sc.Catalogs)
				view := sc.ViewCatalog
				if view == "" {
					view = "(disabled)"
				}
				fmt.Fprintf(w, "View catalog:  %s\n", view)
				fmt.Fprintf(w, "Max file size: %s\n", humanBytes(sc.MaxFileBytes))
				fmt.Fprintf(w, "Config dir:    %s\n", dir)
			})
			return nil
		},
	}
}
