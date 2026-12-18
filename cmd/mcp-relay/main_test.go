package main

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yuanying/mcp-relay/internal/relay"
)

func TestInternalServiceUsesCurrentBearerAndSendsIdentityOnlyOnCall(t *testing.T) {
	dir := t.TempDir()
	token := dir + "/token"
	var closed atomic.Bool
	s := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg struct {
			Method string
			ID     int
			Params json.RawMessage
		}
		if r.Method == http.MethodDelete {
			msg.Method = r.Method
		} else if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
			t.Error(err)
			return
		}
		if msg.Method != "initialize" && r.Header.Get("Authorization") != "Bearer rotated" {
			t.Errorf("missing rotated credential on %s", msg.Method)
		}
		if msg.Method != "tools/call" && (r.Header.Values("Kutara-Resident") != nil || r.Header.Values("Kutara-Room") != nil) {
			t.Errorf("sent house identity on %s", msg.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		switch msg.Method {
		case http.MethodDelete:
			closed.Store(true)
			w.WriteHeader(204)
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "bookshelf-session")
			if r.Header.Get("Authorization") != "Bearer initial" {
				t.Error("missing relay credential on initialize")
			}
			if err := os.WriteFile(token, []byte("rotated\n"), 0600); err != nil {
				t.Error(err)
			}
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"protocolVersion":"2025-11-25"}}`, msg.ID)
		case "notifications/initialized":
			w.WriteHeader(202)
		case "tools/list":
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"tools":[]}}`, msg.ID)
		case "tools/call":
			if r.Header.Get("Kutara-Resident") != "fern" || r.Header.Get("Kutara-Room") != "study" {
				t.Error("missing house identity")
			}
			if string(msg.Params) != `{"name":"review","arguments":{}}` {
				t.Error("changed tool parameters")
			}
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"content":[]}}`, msg.ID)
		default:
			t.Errorf("unexpected method %s", msg.Method)
		}
	}))
	defer s.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw})
	if err := os.WriteFile(dir+"/ca", ca, 0600); err != nil {
		t.Fatal(err)
	}
	data := fmt.Sprintf(`{"servers":[{"id":"bookshelf","kind":"internal","url":%q,"token_file":%q,"ca_file":%q}]}`, s.URL, token, dir+"/ca")
	cfg := config{Audience: "mcp-relay", House: "system:serviceaccount:home:house", TLSCert: "/tls/crt", TLSKey: "/tls/key"}
	if err := json.Unmarshal([]byte(data), &cfg); err != nil || !cfg.valid() {
		t.Fatal("rejected internal service", err)
	}
	servers, err := cfg.openServers()
	if err != nil {
		t.Fatal(err)
	}
	h := relay.Handler{Servers: servers, Check: func(context.Context, string) int { return 200 }, Log: slog.New(slog.DiscardHandler)}
	for _, tc := range []struct{ op, body string }{
		{"call", `{"resident_id":"fern","room_id":"study","name":"review","arguments":{}}`},
		{"list", `{}`},
	} {
		if err := os.WriteFile(token, []byte("initial\n"), 0600); err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "/v1/servers/bookshelf/tools/"+tc.op, strings.NewReader(tc.body))
		r.Header.Set("Kutara-Resident", "spoofed")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		servers["bookshelf"].Wait()
		if !closed.Swap(false) {
			t.Errorf("missing session DELETE after %s", tc.op)
		}
		if w.Code != 200 {
			t.Fatalf("%s returned %d", tc.op, w.Code)
		}
	}
}

func TestRejectMixedCredentialsUnsafeCAAndOAuthCommandsForInternalServices(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/config.json"
	t.Setenv("MCP_RELAY_CONFIG", path)
	const service = `"kind":"internal","token_file":"/run/bookshelf/token"`
	const provider = `"issuer":"https://auth.example","authorization_url":"https://auth.example/login",
		"token_url":"https://auth.example/token","revoke_url":"https://auth.example/revoke",
		"scopes":["read"],"client_file":"/etc/client.json"`
	const oauthOnly = "login and revoke require an OAuth server"
	for _, tc := range []struct {
		name, scheme, fields, command, want string
	}{
		{"OAuth field on internal", "https", service + `,"scopes":[]`, "revoke", "invalid configuration"},
		{"unsupported OAuth protocol", "https", provider + `,"protocol":"unknown"`, "revoke", "invalid configuration"},
		{"removed probe on OAuth", "https", provider + `,"elicitation_probe":true`, "revoke", "invalid configuration"},
		{"service token on OAuth", "https", provider + `,"token_file":"/run/bookshelf/token"`, "revoke", "invalid configuration"},
		{"CA on HTTP", "http", service + `,"ca_file":"/etc/ca.crt"`, "revoke", "invalid configuration"},
		{"missing CA", "https", service + fmt.Sprintf(`,"ca_file":%q`, dir+"/missing"), "revoke", "cannot load internal service CA"},
		{"internal login", "https", service, "login", oauthOnly},
		{"internal revoke", "https", service, "revoke", oauthOnly},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := fmt.Sprintf(`{"audience":"relay","house":"system:serviceaccount:home:house",
				"tls_cert":"/tls/crt","tls_key":"/tls/key","data_dir":%q,"key_file":%q,
				"servers":[{"id":"bookshelf","url":"%s://bookshelf.home.svc/mcp",%s}]}`,
				dir, dir+"/key", tc.scheme, tc.fields)
			if err := os.WriteFile(path, []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			if err := run(t.Context(), []string{tc.command, "bookshelf"}); err == nil || err.Error() != tc.want {
				t.Fatalf("got %v, want %s", err, tc.want)
			}
		})
	}
}

func TestInternalHTTPOnlyToClusterServices(t *testing.T) {
	for _, tc := range []struct {
		host string
		want bool
	}{
		{"bookshelf.home.svc:8080", true},
		{"bookshelf.home.svc.cluster.local", true},
		{"bookshelf.home.svc.example.com", false},
		{"example.com", false},
		{"[fe80::1%25zone.svc]", false},
	} {
		t.Run(tc.host, func(t *testing.T) {
			data := fmt.Sprintf(`{"servers":[{"kind":"internal","id":"bookshelf","url":"http://%s/mcp","token_file":"/run/bookshelf/token"}]}`, tc.host)
			cfg := config{Audience: "mcp-relay", House: "system:serviceaccount:home:house",
				KeyFile: "/key", TLSCert: "/tls/crt", TLSKey: "/tls/key", DataDir: "/data"}
			if got := json.Unmarshal([]byte(data), &cfg) == nil && cfg.valid(); got != tc.want {
				t.Errorf("accepted = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRejectUnsafeDestinationsBeforeUsingCredentials(t *testing.T) {
	server := relay.OAuthConfig{
		ID: "calendar", URL: "https://api.example/mcp", Issuer: "https://oauth.example",
		AuthorizationURL: "https://oauth.example/auth", TokenURL: "https://oauth.example/token", RevokeURL: "https://oauth.example/revoke",
		ClientFile: "/etc/client.json", Scopes: []string{"read"},
	}
	cfg := config{Audience: "mcp-relay", House: "system:serviceaccount:home:house", Servers: servers{oauth: []relay.OAuthConfig{server}},
		KeyFile: "/key", TLSCert: "/tls/crt", TLSKey: "/tls/key", DataDir: "/data"}
	if !cfg.valid() {
		t.Fatal("rejected safe configuration")
	}
	for _, change := range []func(*relay.OAuthConfig){
		func(s *relay.OAuthConfig) { s.URL = "http://example.com/mcp" },
		func(s *relay.OAuthConfig) { s.TokenURL = "http://oauth.example/token" },
		func(s *relay.OAuthConfig) { s.ID = "../other" },
		func(s *relay.OAuthConfig) { s.RegistrationURL = "https://oauth.example/register" },
	} {
		bad := server
		change(&bad)
		cfg.Servers.oauth = []relay.OAuthConfig{bad}
		if cfg.valid() {
			t.Error("accepted unsafe upstream")
		}
	}
	cfg.Servers.oauth = []relay.OAuthConfig{server, server}
	if cfg.valid() {
		t.Error("accepted ambiguous ID")
	}
}
