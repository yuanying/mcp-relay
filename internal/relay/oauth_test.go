package relay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCancelledCallerDoesNotLoseRotatedGrant(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	release := make(chan struct{})
	var used atomic.Bool
	oauth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.FormValue("refresh_token") {
		case "old":
			if used.Swap(true) {
				w.WriteHeader(400)
				return
			}
			cancel()
			<-release
			_, _ = io.WriteString(w, `{"access_token":"fresh","refresh_token":"rotated","expires_in":3600}`)
		case "rotated":
			_, _ = io.WriteString(w, `{"access_token":"next","expires_in":3600}`)
		default:
			w.WriteHeader(400)
		}
	}))
	defer oauth.Close()
	u, err := Open(OAuthConfig{ID: "test", TokenURL: oauth.URL}, t.TempDir(), make([]byte, 32), oauth.Client())
	if err != nil {
		t.Fatal(err)
	}
	if err := u.save(credential{ClientID: "public", Access: "expired", Refresh: "old"}); err != nil {
		t.Fatal(err)
	}
	_, err = u.Access(ctx, "")
	close(release)
	u.Wait()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("caller did not stop on cancellation: %v", err)
	}
	if token, err := u.Access(t.Context(), ""); err != nil || token != "fresh" {
		t.Fatalf("lost access after cancellation: %q, %v", token, err)
	}
	if token, err := u.Access(t.Context(), "fresh"); err != nil || token != "next" {
		t.Fatalf("lost rotated refresh token: %q, %v", token, err)
	}
}

func TestRotatedRefreshSurvivesRestartAndMissingReplacement(t *testing.T) {
	const resource = "https://example.com/mcp"
	oauth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("resource") != resource {
			t.Error("missing resource during refresh")
		}
		switch r.FormValue("refresh_token") {
		case "refresh-one":
			_, _ = io.WriteString(w, `{"access_token":"two","refresh_token":"refresh-two","expires_in":3600}`)
		case "refresh-two":
			_, _ = io.WriteString(w, `{"access_token":"three","expires_in":3600}`)
		default:
			t.Error("lost refresh token")
			w.WriteHeader(400)
		}
	}))
	defer oauth.Close()
	dir := t.TempDir()
	cfg := OAuthConfig{ID: "test", TokenURL: oauth.URL, URL: resource, Resource: true}
	key := make([]byte, 32)
	u, err := Open(cfg, dir, key, oauth.Client())
	if err != nil {
		t.Fatal(err)
	}
	if err := u.save(credential{ClientID: "public", Access: "one", Refresh: "refresh-one", Expires: time.Now().Add(time.Second)}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ rejected, want string }{{"", "two"}, {"one", "two"}, {"two", "three"}, {"three", "three"}} {
		fresh, err := Open(cfg, dir, key, oauth.Client())
		if err != nil {
			t.Fatal(err)
		}
		got, err := fresh.Access(t.Context(), tc.rejected)
		if err != nil || got != tc.want {
			t.Fatalf("access after %q = %q, %v", tc.rejected, got, err)
		}
	}
}

func TestStoredGrantCannotBeReadWithoutKeyOrReusedAtAnotherURL(t *testing.T) {
	dir := t.TempDir()
	key := make([]byte, 32)
	cfg := OAuthConfig{ID: "calendar", URL: "https://example.com/mcp"}
	u, err := Open(cfg, dir, key, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	if err := u.save(credential{Access: "access-sentinel", Refresh: "refresh-sentinel", Expires: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		data, err := os.ReadFile(dir + "/" + e.Name())
		if err != nil || bytes.Contains(data, []byte("sentinel")) {
			t.Fatal("unprotected credentials on disk", err)
		}
	}
	wrong, err := Open(cfg, dir, bytes.Repeat([]byte{1}, 32), http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wrong.Access(t.Context(), ""); err == nil {
		t.Fatal("wrong key accepted")
	}
	cfg.URL = "https://elsewhere.example/mcp"
	other, err := Open(cfg, dir, key, http.DefaultClient)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Access(t.Context(), ""); err == nil {
		t.Fatal("reused token with another endpoint")
	}
}

func TestDynamicLoginBindsCodeToLoopbackAndRevokeEndsAccess(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	loopback := "http://" + l.Addr().String()
	const resource = "https://example.com/mcp"
	challenge := make(chan string, 1)
	revoked := make(chan string, 2)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/register":
			var reg struct {
				URIs []string `json:"redirect_uris"`
			}
			if json.NewDecoder(r.Body).Decode(&reg) != nil || len(reg.URIs) != 1 || reg.URIs[0] != loopback+"/callback" {
				t.Error("bad dynamic registration")
			}
			_, _ = io.WriteString(w, `{"client_id":"registered"}`)
		case "/token":
			if r.FormValue("resource") != resource {
				t.Error("missing resource during code exchange")
			}
			sum := sha256.Sum256([]byte(r.FormValue("code_verifier")))
			if r.FormValue("client_id") != "registered" || r.FormValue("code") != "ok" || r.FormValue("redirect_uri") != loopback+"/callback" || base64.RawURLEncoding.EncodeToString(sum[:]) != <-challenge {
				t.Error("unbound code")
			}
			_, _ = io.WriteString(w, `{"access_token":"access","refresh_token":"refresh","expires_in":3600}`)
		case "/revoke":
			revoked <- r.FormValue("token")
		default:
			w.WriteHeader(404)
		}
	}))
	defer provider.Close()
	cfg := OAuthConfig{ID: "test", URL: resource, Resource: true, RegistrationURL: provider.URL + "/register", AuthorizationURL: provider.URL + "/authorize", TokenURL: provider.URL + "/token", RevokeURL: provider.URL + "/revoke"}
	u, err := Open(cfg, t.TempDir(), make([]byte, 32), provider.Client())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- u.Login(ctx, l, io.Discard) }()
	browser := &http.Client{CheckRedirect: NoRedirect, Timeout: 5 * time.Second}
	res, err := browser.Get(loopback + "/login")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	location, err := res.Location()
	if err != nil {
		t.Fatal(err)
	}
	q := location.Query()
	if q.Get("resource") != resource {
		t.Error("missing resource during authorization")
	}
	if !strings.HasPrefix(location.String(), provider.URL+"/authorize?") || q.Get("code_challenge_method") != "S256" || q.Get("state") == "" {
		t.Fatal("bad authorization request")
	}
	challenge <- q.Get("code_challenge")
	for _, state := range []string{"wrong", q.Get("state")} {
		res, err = browser.Get(fmt.Sprintf("%s/callback?state=%s&code=ok", loopback, url.QueryEscape(state)))
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if state == "wrong" && res.StatusCode != 400 {
			t.Fatal("bad state accepted")
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got, err := u.Access(ctx, ""); err != nil || got != "access" {
		t.Fatal("login did not install grant", err)
	}
	if err := u.Revoke(ctx); err != nil {
		t.Fatal(err)
	}
	close(revoked)
	found := false
	for token := range revoked {
		if token == "refresh" {
			found = true
		}
	}
	if !found {
		t.Fatal("no remote revocation")
	}
	if _, err := u.Access(ctx, ""); err == nil {
		t.Fatal("still authorized")
	}
}
