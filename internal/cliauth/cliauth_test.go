package cliauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeIdP implements just enough OIDC for the CLI flows and records what
// it was sent.
type fakeIdP struct {
	srv        *httptest.Server
	mu         sync.Mutex
	challenge  string
	resources  []string
	refreshes  int
	devicePoll int
}

func newFakeIdP(t *testing.T) *fakeIdP {
	f := &fakeIdP{}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"authorization_endpoint":        f.srv.URL + "/authorize",
			"token_endpoint":                f.srv.URL + "/token",
			"device_authorization_endpoint": f.srv.URL + "/device",
		})
	})
	mux.HandleFunc("/authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		f.mu.Lock()
		f.challenge = q.Get("code_challenge")
		f.resources = append(f.resources, q.Get("resource"))
		f.mu.Unlock()
		if q.Get("code_challenge_method") != "S256" {
			http.Error(w, "pkce required", 400)
			return
		}
		http.Redirect(w, r, q.Get("redirect_uri")+"?code=thecode&state="+url.QueryEscape(q.Get("state")), http.StatusFound)
	})
	mux.HandleFunc("/device", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		f.resources = append(f.resources, r.Form.Get("resource"))
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"device_code": "dev123", "user_code": "ABCD-EFGH", "verification_uri": f.srv.URL + "/activate",
			"verification_uri_complete": f.srv.URL + "/activate?code=ABCD-EFGH", "expires_in": 60, "interval": 1,
		})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		defer f.mu.Unlock()
		f.resources = append(f.resources, r.Form.Get("resource"))
		w.Header().Set("Content-Type", "application/json")
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
			if base64.RawURLEncoding.EncodeToString(sum[:]) != f.challenge || r.Form.Get("code") != "thecode" {
				w.WriteHeader(400)
				_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
				return
			}
			_, _ = io.WriteString(w, `{"access_token":"at-1","refresh_token":"rt-1","token_type":"Bearer","expires_in":3600}`)
		case "urn:ietf:params:oauth:grant-type:device_code":
			f.devicePoll++
			if f.devicePoll < 2 {
				w.WriteHeader(400)
				_, _ = io.WriteString(w, `{"error":"authorization_pending"}`)
				return
			}
			_, _ = io.WriteString(w, `{"access_token":"at-dev","refresh_token":"rt-dev","token_type":"Bearer","expires_in":3600}`)
		case "refresh_token":
			f.refreshes++
			_, _ = io.WriteString(w, `{"access_token":"at-2","refresh_token":"rt-2","token_type":"Bearer","expires_in":3600}`)
		}
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func fakeServer(t *testing.T, issuer string) string {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": issuer, "client_id": "local-photo-cli", "resource": "https://photo-api.test",
			"scopes": []string{"openid", "offline_access"},
		})
	}))
	t.Cleanup(s.Close)
	return s.URL
}

func TestBrowserLoginAndRefresh(t *testing.T) {
	t.Setenv("LOCAL_PHOTO_CONFIG_DIR", t.TempDir())
	t.Setenv("LOCAL_PHOTO_TOKEN", "")
	idp := newFakeIdP(t)
	server := fakeServer(t, idp.srv.URL)

	// Play the browser: follow the printed authorize URL.
	pr, pw := io.Pipe()
	go func() {
		buf := make([]byte, 4096)
		var out strings.Builder
		for {
			n, err := pr.Read(buf)
			out.Write(buf[:n])
			if i := strings.Index(out.String(), idp.srv.URL+"/authorize"); i >= 0 {
				rest := out.String()[i:]
				if j := strings.IndexAny(rest, " \n"); j > 0 {
					resp, err := http.Get(rest[:j])
					if err == nil {
						resp.Body.Close()
					}
					_, _ = io.Copy(io.Discard, pr)
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	creds, cfg, err := Login(context.Background(), LoginOptions{Server: server, NoBrowser: true, Port: 38799, Prompt: pw})
	pw.Close()
	if err != nil {
		t.Fatal(err)
	}
	if creds.AccessToken != "at-1" || creds.RefreshToken != "rt-1" || cfg.ClientID != "local-photo-cli" {
		t.Fatalf("creds = %+v cfg = %+v", creds, cfg)
	}
	for _, r := range idp.resources {
		if r != "https://photo-api.test" {
			t.Fatalf("every authorize/token request must carry the resource indicator, got %q", idp.resources)
		}
	}

	ts := TokenSource(server)
	if tok, err := ts(context.Background()); err != nil || tok != "at-1" {
		t.Fatalf("token = %q, %v", tok, err)
	}
	// Expire it: the next call refreshes and persists the rotated token.
	creds.Expiry = time.Now().Add(-time.Minute)
	if err := SaveCredentials(creds); err != nil {
		t.Fatal(err)
	}
	ts = TokenSource(server)
	if tok, err := ts(context.Background()); err != nil || tok != "at-2" || idp.refreshes != 1 {
		t.Fatalf("refreshed token = %q, %v (refreshes %d)", tok, err, idp.refreshes)
	}
	stored, _ := LoadCredentials()
	if stored.RefreshToken != "rt-2" {
		t.Fatalf("rotated refresh token not saved: %+v", stored)
	}
	// Wrong server: refuse to send this server's token elsewhere.
	if _, err := TokenSource("https://elsewhere.test")(context.Background()); err == nil {
		t.Fatal("token for another server must not be used")
	}
	if err := Logout(); err != nil {
		t.Fatal(err)
	}
	if tok, err := TokenSource(server)(context.Background()); err != nil || tok != "" {
		t.Fatalf("after logout no token should be sent, got %q, %v", tok, err)
	}
	t.Setenv("LOCAL_PHOTO_TOKEN", "static")
	if tok, _ := TokenSource(server)(context.Background()); tok != "static" {
		t.Fatal("LOCAL_PHOTO_TOKEN should win")
	}
}

func TestDeviceLogin(t *testing.T) {
	t.Setenv("LOCAL_PHOTO_CONFIG_DIR", t.TempDir())
	idp := newFakeIdP(t)
	server := fakeServer(t, idp.srv.URL)
	var prompt strings.Builder
	creds, _, err := Login(context.Background(), LoginOptions{Server: server, Device: true, Prompt: &prompt})
	if err != nil {
		t.Fatal(err)
	}
	if creds.AccessToken != "at-dev" || !strings.Contains(prompt.String(), "ABCD-EFGH") {
		t.Fatalf("creds = %+v prompt = %q", creds, prompt.String())
	}
}
