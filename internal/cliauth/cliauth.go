// Package cliauth handles the CLI's configuration and SSO login: OIDC
// authorization code + PKCE with a loopback redirect (browser), or the
// device authorization grant (headless, e.g. when an AI agent drives the
// CLI and a human approves on another device). Access tokens are requested
// for the server's API resource (RFC 8707), stored with the refresh token
// in the user's config directory (mode 0600) and refreshed automatically.
package cliauth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"

	"github.com/nathanamorin/local-photo/internal/client"
)

// ErrLoginRequired means there are no usable credentials.
var ErrLoginRequired = errors.New("not logged in (or the session expired): run `local-photo login` (use `--device` on a machine without a browser)")

// Config is persisted in config.json.
type Config struct {
	Server   string   `json:"server"`
	Issuer   string   `json:"issuer,omitempty"`
	ClientID string   `json:"client_id,omitempty"`
	Resource string   `json:"resource,omitempty"`
	Scopes   []string `json:"scopes,omitempty"`
}

// Credentials are persisted in credentials.json.
type Credentials struct {
	Server       string    `json:"server"`
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	TokenType    string    `json:"token_type,omitempty"`
	Expiry       time.Time `json:"expiry"`
	TokenURL     string    `json:"token_url"`
	ClientID     string    `json:"client_id"`
	Resource     string    `json:"resource"`
}

// Dir returns the CLI config directory: $LOCAL_PHOTO_CONFIG_DIR, else
// $XDG_CONFIG_HOME/local-photo, else ~/.config/local-photo.
func Dir() (string, error) {
	if d := os.Getenv("LOCAL_PHOTO_CONFIG_DIR"); d != "" {
		return d, nil
	}
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, "local-photo"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "local-photo"), nil
}

func readJSON(name string, v any) error {
	dir, err := Dir()
	if err != nil {
		return err
	}
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func writeJSON(name string, v any) error {
	dir, err := Dir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+name+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, name))
}

// LoadConfig reads config.json (a missing file is an empty config).
func LoadConfig() (Config, error) {
	var c Config
	err := readJSON("config.json", &c)
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	return c, err
}

// SaveConfig writes config.json.
func SaveConfig(c Config) error { return writeJSON("config.json", c) }

// LoadCredentials reads credentials.json.
func LoadCredentials() (Credentials, error) {
	var c Credentials
	err := readJSON("credentials.json", &c)
	if errors.Is(err, os.ErrNotExist) {
		return c, ErrLoginRequired
	}
	return c, err
}

// SaveCredentials writes credentials.json (mode 0600).
func SaveCredentials(c Credentials) error { return writeJSON("credentials.json", c) }

// Logout deletes stored credentials.
func Logout() error {
	dir, err := Dir()
	if err != nil {
		return err
	}
	err = os.Remove(filepath.Join(dir, "credentials.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// TokenSource returns a client.TokenFunc for server: LOCAL_PHOTO_TOKEN if
// set, else the stored credentials, refreshed when close to expiry.
func TokenSource(server string) client.TokenFunc {
	var mu sync.Mutex
	var cached *Credentials
	return func(ctx context.Context) (string, error) {
		if t := os.Getenv("LOCAL_PHOTO_TOKEN"); t != "" {
			return t, nil
		}
		mu.Lock()
		defer mu.Unlock()
		if cached == nil {
			c, err := LoadCredentials()
			if errors.Is(err, ErrLoginRequired) {
				// Not logged in: send no token and let the server decide (a
				// development server accepts that; a real one answers 401,
				// which the CLI reports as "login required").
				return "", nil
			}
			if err != nil {
				return "", err
			}
			if strings.TrimSuffix(c.Server, "/") != strings.TrimSuffix(server, "/") {
				return "", fmt.Errorf("stored login is for %s, not %s: %w", c.Server, server, ErrLoginRequired)
			}
			cached = &c
		}
		if time.Until(cached.Expiry) > time.Minute {
			return cached.AccessToken, nil
		}
		if cached.RefreshToken == "" {
			return "", ErrLoginRequired
		}
		next, err := refresh(ctx, *cached)
		if err != nil {
			return "", fmt.Errorf("refreshing session failed (%v): %w", err, ErrLoginRequired)
		}
		if err := SaveCredentials(next); err != nil {
			return "", err
		}
		cached = &next
		return next.AccessToken, nil
	}
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	Error        string `json:"error"`
	ErrorDesc    string `json:"error_description"`
}

// refresh runs a refresh_token grant, carrying the resource indicator so
// the new access token keeps the API audience.
func refresh(ctx context.Context, c Credentials) (Credentials, error) {
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {c.RefreshToken},
		"client_id":     {c.ClientID},
	}
	if c.Resource != "" {
		form.Set("resource", c.Resource)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return c, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return c, err
	}
	defer resp.Body.Close()
	var tr tokenResponse
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err := json.Unmarshal(body, &tr); err != nil {
		return c, fmt.Errorf("token endpoint returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if resp.StatusCode != http.StatusOK || tr.AccessToken == "" {
		return c, fmt.Errorf("token endpoint returned %d: %s %s", resp.StatusCode, tr.Error, tr.ErrorDesc)
	}
	c.AccessToken = tr.AccessToken
	if tr.RefreshToken != "" {
		c.RefreshToken = tr.RefreshToken // rotated
	}
	c.TokenType = tr.TokenType
	c.Expiry = expiry(tr.ExpiresIn)
	return c, nil
}

func expiry(expiresIn int64) time.Time {
	if expiresIn <= 0 {
		expiresIn = 300
	}
	return time.Now().Add(time.Duration(expiresIn) * time.Second)
}

// providerMetadata is the subset of OIDC discovery we use.
type providerMetadata struct {
	AuthorizationEndpoint       string `json:"authorization_endpoint"`
	TokenEndpoint               string `json:"token_endpoint"`
	DeviceAuthorizationEndpoint string `json:"device_authorization_endpoint"`
}

func discover(ctx context.Context, issuer string) (providerMetadata, error) {
	var m providerMetadata
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(issuer, "/")+"/.well-known/openid-configuration", nil)
	if err != nil {
		return m, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return m, fmt.Errorf("OIDC discovery: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return m, fmt.Errorf("OIDC discovery: %s returned %d", req.URL, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		return m, fmt.Errorf("OIDC discovery: %w", err)
	}
	if m.AuthorizationEndpoint == "" || m.TokenEndpoint == "" {
		return m, errors.New("OIDC discovery: missing authorization or token endpoint")
	}
	return m, nil
}

// LoginOptions controls Login.
type LoginOptions struct {
	Server   string
	ClientID string // override the server-advertised client
	Device   bool   // device authorization grant instead of the browser
	// NoBrowser prints the URL instead of opening a browser.
	NoBrowser bool
	// Port for the loopback redirect (http://127.0.0.1:<port>/callback);
	// it must be registered as a callback URL on the OIDC client.
	Port int
	// Prompt receives human-facing instructions (URLs, codes).
	Prompt io.Writer
}

// Login authenticates against the server's IdP and stores credentials.
func Login(ctx context.Context, o LoginOptions) (Credentials, Config, error) {
	server := strings.TrimSuffix(o.Server, "/")
	cl := client.New(server, nil)
	ac, err := cl.AuthConfig(ctx)
	if err != nil {
		return Credentials{}, Config{}, fmt.Errorf("fetching login settings from %s: %w", server, err)
	}
	if o.ClientID != "" {
		ac.ClientID = o.ClientID
	}
	if ac.Issuer == "" || ac.ClientID == "" {
		return Credentials{}, Config{}, fmt.Errorf("server %s has no OIDC issuer/client configured (LOCAL_PHOTO_OIDC_ISSUER / LOCAL_PHOTO_OIDC_CLIENT_ID)", server)
	}
	meta, err := discover(ctx, ac.Issuer)
	if err != nil {
		return Credentials{}, Config{}, err
	}
	cfg := Config{Server: server, Issuer: ac.Issuer, ClientID: ac.ClientID, Resource: ac.Resource, Scopes: ac.Scopes}
	oc := &oauth2.Config{
		ClientID: ac.ClientID,
		Endpoint: oauth2.Endpoint{
			AuthURL: meta.AuthorizationEndpoint, TokenURL: meta.TokenEndpoint,
			DeviceAuthURL: meta.DeviceAuthorizationEndpoint, AuthStyle: oauth2.AuthStyleInParams,
		},
		Scopes: ac.Scopes,
	}
	var resourceOpt []oauth2.AuthCodeOption
	if ac.Resource != "" {
		resourceOpt = append(resourceOpt, oauth2.SetAuthURLParam("resource", ac.Resource))
	}
	prompt := o.Prompt
	if prompt == nil {
		prompt = os.Stderr
	}

	var tok *oauth2.Token
	if o.Device {
		if meta.DeviceAuthorizationEndpoint == "" {
			return Credentials{}, Config{}, errors.New("the identity provider doesn't support device login; use the browser login")
		}
		da, err := oc.DeviceAuth(ctx, resourceOpt...)
		if err != nil {
			return Credentials{}, Config{}, fmt.Errorf("starting device login: %w", err)
		}
		link := da.VerificationURIComplete
		if link == "" {
			link = da.VerificationURI
		}
		fmt.Fprintf(prompt, "To sign in, open this URL on any device and approve the request:\n\n  %s\n\n", link)
		if da.UserCode != "" {
			fmt.Fprintf(prompt, "If asked, enter the code: %s\n\n", da.UserCode)
		}
		fmt.Fprintln(prompt, "Waiting for approval…")
		tok, err = oc.DeviceAccessToken(ctx, da, resourceOpt...)
		if err != nil {
			return Credentials{}, Config{}, fmt.Errorf("device login: %w", err)
		}
	} else {
		tok, err = browserLogin(ctx, oc, o, resourceOpt, prompt)
		if err != nil {
			return Credentials{}, Config{}, err
		}
	}

	creds := Credentials{
		Server: server, AccessToken: tok.AccessToken, RefreshToken: tok.RefreshToken, TokenType: tok.TokenType,
		Expiry: tok.Expiry, TokenURL: meta.TokenEndpoint, ClientID: ac.ClientID, Resource: ac.Resource,
	}
	if creds.Expiry.IsZero() {
		creds.Expiry = expiry(0)
	}
	if err := SaveConfig(cfg); err != nil {
		return creds, cfg, err
	}
	return creds, cfg, SaveCredentials(creds)
}

func browserLogin(ctx context.Context, oc *oauth2.Config, o LoginOptions, extra []oauth2.AuthCodeOption, prompt io.Writer) (*oauth2.Token, error) {
	port := o.Port
	if port == 0 {
		port = DefaultCallbackPort
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return nil, fmt.Errorf("listening for the login callback on 127.0.0.1:%d (%w); pass --port or use --device", port, err)
	}
	defer ln.Close()
	oc.RedirectURL = fmt.Sprintf("http://127.0.0.1:%d/callback", port)

	verifier := oauth2.GenerateVerifier()
	stateBytes := make([]byte, 24)
	_, _ = rand.Read(stateBytes)
	state := base64.RawURLEncoding.EncodeToString(stateBytes)
	authURL := oc.AuthCodeURL(state, append([]oauth2.AuthCodeOption{oauth2.S256ChallengeOption(verifier)}, extra...)...)

	type result struct {
		code string
		err  error
	}
	done := make(chan result, 1)
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/callback" {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		var res result
		switch {
		case q.Get("state") != state:
			res.err = errors.New("login callback had the wrong state parameter")
		case q.Get("error") != "":
			res.err = fmt.Errorf("login failed: %s %s", q.Get("error"), q.Get("error_description"))
		case q.Get("code") == "":
			res.err = errors.New("login callback had no code")
		default:
			res.code = q.Get("code")
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if res.err != nil {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, "<!doctype html><title>local-photo</title><p>Login failed. You can close this tab and check the terminal.</p>")
		} else {
			fmt.Fprint(w, "<!doctype html><title>local-photo</title><p>Signed in to local-photo. You can close this tab.</p>")
		}
		select {
		case done <- res:
		default:
		}
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	fmt.Fprintf(prompt, "Open this URL to sign in:\n\n  %s\n\n", authURL)
	if !o.NoBrowser {
		if err := openBrowser(authURL); err != nil {
			fmt.Fprintln(prompt, "(Couldn't open a browser automatically; open the URL above.)")
		}
	}
	fmt.Fprintln(prompt, "Waiting for the browser to finish signing in…")

	var res result
	select {
	case res = <-done:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(10 * time.Minute):
		return nil, errors.New("timed out waiting for the browser login")
	}
	if res.err != nil {
		return nil, res.err
	}
	tok, err := oc.Exchange(ctx, res.code, append([]oauth2.AuthCodeOption{oauth2.VerifierOption(verifier)}, extra...)...)
	if err != nil {
		return nil, fmt.Errorf("exchanging the login code: %w", err)
	}
	return tok, nil
}

// DefaultCallbackPort is the loopback port registered on the OIDC client.
const DefaultCallbackPort = 38751

func openBrowser(u string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", u)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	return cmd.Start()
}
