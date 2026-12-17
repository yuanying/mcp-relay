package main

import (
	"testing"

	"github.com/yuanying/mcp-relay/internal/relay"
)

func TestRejectUnsafeDestinationsBeforeUsingCredentials(t *testing.T) {
	server := relay.Server{
		ID: "calendar", URL: "https://api.example/mcp", Issuer: "https://oauth.example",
		AuthorizationURL: "https://oauth.example/auth", TokenURL: "https://oauth.example/token", RevokeURL: "https://oauth.example/revoke",
		ClientFile: "/etc/client.json", Scopes: []string{"read"},
	}
	cfg := config{Audience: "mcp-relay", House: "system:serviceaccount:home:house", Servers: []relay.Server{server},
		KeyFile: "/key", TLSCert: "/tls/crt", TLSKey: "/tls/key", DataDir: "/data"}
	if !cfg.valid() {
		t.Fatal("rejected safe configuration")
	}
	for _, change := range []func(*relay.Server){
		func(s *relay.Server) { s.URL = "http://example.com/mcp" },
		func(s *relay.Server) { s.TokenURL = "http://oauth.example/token" },
		func(s *relay.Server) { s.ID = "../other" },
		func(s *relay.Server) { s.RegistrationURL = "https://oauth.example/register" },
	} {
		bad := server
		change(&bad)
		cfg.Servers = []relay.Server{bad}
		if cfg.valid() {
			t.Error("accepted unsafe upstream")
		}
	}
	cfg.Servers = []relay.Server{server, server}
	if cfg.valid() {
		t.Error("accepted ambiguous ID")
	}
}
