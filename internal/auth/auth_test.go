package auth

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/labstack/echo/v4"
)

func whoami(c echo.Context) error { return c.String(http.StatusOK, User(c)) }

func do(e *echo.Echo, path string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec
}

func TestHeader(t *testing.T) {
	e := echo.New()
	e.GET("/me", whoami, Header(""))
	if rec := do(e, "/me", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no header: %d", rec.Code)
	}
	if rec := do(e, "/me", map[string]string{UserHeader: "alice"}); rec.Body.String() != "alice" {
		t.Fatalf("header user: %q", rec.Body.String())
	}
	dev := echo.New()
	dev.GET("/me", whoami, Header("dev"))
	if rec := do(dev, "/me", nil); rec.Body.String() != "dev" {
		t.Fatalf("dev user: %q", rec.Body.String())
	}
}

func TestBearer(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	jwks := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}}
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(jwks)
	}))
	defer idp.Close()
	issuer := idp.URL
	resource := "https://photo-api.example.test"

	signer, _ := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithHeader("kid", "k1"))
	mint := func(aud, sub string, exp time.Duration) string {
		tok, err := jwt.Signed(signer).Claims(jwt.Claims{
			Issuer: issuer, Subject: sub, Audience: jwt.Audience{aud},
			Expiry: jwt.NewNumericDate(time.Now().Add(exp)), IssuedAt: jwt.NewNumericDate(time.Now()),
		}).Serialize()
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}

	b, err := NewBearer(OIDCConfig{Issuer: issuer, Resource: resource, ClientID: "cli", Scopes: []string{"openid"}})
	if err != nil {
		t.Fatal(err)
	}
	e := echo.New()
	b.Register(e)
	e.GET("/api/v1/me", whoami, b.Middleware)

	rec := do(e, "/api/v1/me", map[string]string{UserHeader: "mallory"})
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Header().Get("WWW-Authenticate"), "resource_metadata=") {
		t.Fatalf("forged header must not authenticate: %d %q", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}
	if rec := do(e, "/api/v1/me", map[string]string{"Authorization": "Bearer " + mint(resource, "user-1", time.Hour)}); rec.Body.String() != "user-1" {
		t.Fatalf("valid token: %d %q", rec.Code, rec.Body.String())
	}
	if rec := do(e, "/api/v1/me", map[string]string{"Authorization": "Bearer " + mint("other-client", "user-1", time.Hour)}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong audience accepted: %d", rec.Code)
	}
	if rec := do(e, "/api/v1/me", map[string]string{"Authorization": "Bearer " + mint(resource, "user-1", -time.Minute)}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired token accepted: %d", rec.Code)
	}

	rec = do(e, "/api/v1/auth-config", nil)
	var cc ClientConfig
	if err := json.Unmarshal(rec.Body.Bytes(), &cc); err != nil || cc.ClientID != "cli" || cc.Resource != resource {
		t.Fatalf("auth-config = %s", rec.Body.String())
	}
	if rec := do(e, "/.well-known/oauth-protected-resource", nil); rec.Code != http.StatusOK {
		t.Fatalf("protected resource metadata: %d", rec.Code)
	}

	if _, err := NewBearer(OIDCConfig{}); err == nil {
		t.Fatal("expected error without issuer or dev user")
	}
}
