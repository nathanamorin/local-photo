// Package auth resolves the caller's identity on local-photo's two front
// doors:
//
//   - The web listener sits behind the Pocket ID SSO gate (oauth2-proxy as
//     an Istio ext_authz provider), which authenticates the browser and
//     injects X-Auth-Request-User. The server trusts that header there and
//     fails closed (401) without it. That is only safe because nothing but
//     the gate can reach the listener (NetworkPolicy) - same posture as
//     local-recipes and local-journal.
//
//   - The API listener is for the CLI (and other non-browser clients),
//     which can't follow the gate's 302 login redirect. It is its own OAuth
//     2.0 protected resource (RFC 9728), like local-recipes' MCP server: it
//     verifies Pocket ID JWT access tokens whose aud is this server's
//     resource URL (RFC 8707/9068), and maps their sub (the same value
//     oauth2-proxy forwards as X-Auth-Request-User) to the user. Any
//     client-supplied X-Auth-Request-User is ignored there.
package auth

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/labstack/echo/v4"
)

// UserHeader is set by oauth2-proxy on requests that passed the SSO gate.
const UserHeader = "X-Auth-Request-User"

// EmailHeader is set by oauth2-proxy alongside UserHeader.
const EmailHeader = "X-Auth-Request-Email"

const userKey = "local-photo-user"

// User returns the authenticated user ID set by one of the middlewares.
func User(c echo.Context) string {
	s, _ := c.Get(userKey).(string)
	return s
}

func unauthorized(c echo.Context, msg string) error {
	return c.JSON(http.StatusUnauthorized, map[string]string{"error": msg})
}

// Header trusts the SSO gate's identity header. devUser (local
// development only) is assumed when the header is absent.
func Header(devUser string) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			u := strings.TrimSpace(c.Request().Header.Get(UserHeader))
			if u == "" {
				u = devUser
			}
			if u == "" {
				return unauthorized(c, "not signed in: this listener must be reached through the SSO gate")
			}
			c.Set(userKey, u)
			return next(c)
		}
	}
}

// OIDCConfig configures bearer-token verification.
type OIDCConfig struct {
	Issuer   string
	JWKSURL  string // default <issuer>/.well-known/jwks.json
	Resource string // expected aud; also advertised to clients
	ClientID string // public client the CLI should use (advertised)
	Scopes   []string
	// DevUser, when set, is accepted for requests without a token (local
	// development only).
	DevUser string
}

// Bearer verifies OAuth access tokens on the API listener.
type Bearer struct {
	cfg         OIDCConfig
	verifier    *oidc.IDTokenVerifier
	metadataURL string
}

const protectedResourcePrefix = "/.well-known/oauth-protected-resource"

// NewBearer builds a verifier. With an empty issuer only DevUser works,
// which is rejected unless DevUser is set.
func NewBearer(cfg OIDCConfig) (*Bearer, error) {
	b := &Bearer{cfg: cfg}
	cfg.Issuer = strings.TrimSuffix(cfg.Issuer, "/")
	b.cfg.Issuer = cfg.Issuer
	if cfg.Issuer == "" {
		if cfg.DevUser == "" {
			return nil, fmt.Errorf("an OIDC issuer is required for the API listener (or a dev user for local development)")
		}
		return b, nil
	}
	u, err := url.Parse(cfg.Resource)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("OIDC resource %q must be an absolute URL", cfg.Resource)
	}
	jwks := cfg.JWKSURL
	if jwks == "" {
		jwks = cfg.Issuer + "/.well-known/jwks.json"
	}
	// NewRemoteKeySet fetches and rotates keys lazily, so an IdP outage at
	// startup doesn't crash-loop the server. ClientID is the expected
	// audience: tokens minted for anything else (including ID tokens, whose
	// aud is a client ID) are rejected.
	keys := oidc.NewRemoteKeySet(context.Background(), jwks)
	b.verifier = oidc.NewVerifier(cfg.Issuer, keys, &oidc.Config{ClientID: cfg.Resource})
	b.metadataURL = u.Scheme + "://" + u.Host + protectedResourcePrefix + strings.TrimSuffix(u.Path, "/")
	return b, nil
}

// Middleware authenticates the request's bearer token.
func (b *Bearer) Middleware(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		r := c.Request()
		r.Header.Del(UserHeader)
		raw, ok := bearerToken(r)
		if !ok {
			if b.cfg.DevUser != "" {
				c.Set(userKey, b.cfg.DevUser)
				return next(c)
			}
			return b.challenge(c, "")
		}
		if b.verifier == nil {
			return b.challenge(c, "invalid_token")
		}
		tok, err := b.verifier.Verify(r.Context(), raw)
		if err != nil || tok.Subject == "" {
			slog.Debug("rejecting bearer token", "err", err)
			return b.challenge(c, "invalid_token")
		}
		c.Set(userKey, tok.Subject)
		return next(c)
	}
}

func (b *Bearer) challenge(c echo.Context, code string) error {
	v := "Bearer"
	var parts []string
	if b.metadataURL != "" {
		parts = append(parts, fmt.Sprintf("resource_metadata=%q", b.metadataURL))
	}
	if code != "" {
		parts = append(parts, fmt.Sprintf("error=%q", code))
	}
	if len(parts) > 0 {
		v += " " + strings.Join(parts, ", ")
	}
	c.Response().Header().Set("WWW-Authenticate", v)
	msg := "missing bearer token: run `local-photo login`"
	if code != "" {
		msg = "invalid or expired token: run `local-photo login`"
	}
	return unauthorized(c, msg)
}

// ClientConfig is what the CLI needs to log in, served unauthenticated.
type ClientConfig struct {
	Issuer   string   `json:"issuer"`
	ClientID string   `json:"client_id"`
	Resource string   `json:"resource"`
	Scopes   []string `json:"scopes"`
}

// Register adds the unauthenticated discovery endpoints to e.
func (b *Bearer) Register(e *echo.Echo) {
	e.GET("/api/v1/auth-config", func(c echo.Context) error {
		return c.JSON(http.StatusOK, ClientConfig{
			Issuer: b.cfg.Issuer, ClientID: b.cfg.ClientID, Resource: b.cfg.Resource, Scopes: b.cfg.Scopes,
		})
	})
	if b.metadataURL == "" {
		return
	}
	meta := func(c echo.Context) error {
		return c.JSON(http.StatusOK, map[string]any{
			"resource":                 b.cfg.Resource,
			"authorization_servers":    []string{b.cfg.Issuer},
			"scopes_supported":         b.cfg.Scopes,
			"bearer_methods_supported": []string{"header"},
			"resource_name":            "local-photo",
		})
	}
	u, _ := url.Parse(b.metadataURL)
	e.GET(u.Path, meta)
	if u.Path != protectedResourcePrefix {
		e.GET(protectedResourcePrefix, meta)
	}
}

func bearerToken(r *http.Request) (string, bool) {
	scheme, tok, found := strings.Cut(r.Header.Get("Authorization"), " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	tok = strings.TrimSpace(tok)
	return tok, tok != ""
}
