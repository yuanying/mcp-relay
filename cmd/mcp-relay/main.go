package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/yuanying/mcp-relay/internal/relay"
)

var version = "dev"

type config struct {
	Audience string         `json:"audience"`
	House    string         `json:"house"`
	TLSCert  string         `json:"tls_cert"`
	TLSKey   string         `json:"tls_key"`
	KeyFile  string         `json:"key_file"`
	DataDir  string         `json:"data_dir"`
	Servers  []relay.Server `json:"servers"`
}

func (c config) valid() bool {
	house := regexp.MustCompile(`^system:serviceaccount:[a-z0-9-]+:[a-z0-9.-]+$`)
	id := regexp.MustCompile(`^[a-z][a-z0-9]*$`)
	if strings.TrimSpace(c.Audience) == "" || !house.MatchString(c.House) || len(c.Servers) == 0 {
		return false
	}
	for _, file := range []string{c.TLSCert, c.TLSKey, c.DataDir, c.KeyFile} {
		if !filepath.IsAbs(file) {
			return false
		}
	}
	seen := map[string]bool{}
	for _, s := range c.Servers {
		if !id.MatchString(s.ID) || seen[s.ID] || len(s.Scopes) == 0 {
			return false
		}
		seen[s.ID] = true
		urls := []string{s.URL, s.Issuer, s.AuthorizationURL, s.TokenURL, s.RevokeURL}
		if s.RegistrationURL != "" {
			if s.ClientFile != "" {
				return false
			}
			urls = append(urls, s.RegistrationURL)
		} else if !filepath.IsAbs(s.ClientFile) {
			return false
		}
		for _, raw := range urls {
			u, err := url.Parse(raw)
			if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.ContainsAny(raw, "?#") {
				return false
			}
		}
	}
	return true
}

func main() {
	log.SetOutput(io.Discard)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 1 && args[0] == "version" {
		fmt.Println(version)
		return nil
	}
	serving := len(args) == 1 && args[0] == "serve"
	manage := len(args) == 2 && (args[0] == "login" || args[0] == "revoke")
	if !serving && !manage {
		return errors.New("usage: mcp-relay serve | login ID | revoke ID | version")
	}
	path := os.Getenv("MCP_RELAY_CONFIG")
	if path == "" {
		path = "/etc/mcp-relay/config.json"
	}
	data, err := os.ReadFile(path)
	var c config
	if err != nil || !json.Valid(data) {
		return errors.New("cannot read JSON configuration")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&c) != nil || !c.valid() {
		return errors.New("invalid configuration")
	}
	key, err := os.ReadFile(c.KeyFile)
	if err != nil {
		return errors.New("cannot read encryption key")
	}
	if os.MkdirAll(c.DataDir, 0700) != nil {
		return errors.New("cannot create grant directory")
	}
	client := &http.Client{CheckRedirect: relay.NoRedirect}
	servers := map[string]*relay.Upstream{}
	for _, s := range c.Servers {
		u, err := relay.Open(s, c.DataDir, key, client)
		if err != nil {
			return errors.New("cannot initialize encrypted storage")
		}
		servers[s.ID] = u
	}
	if serving {
		return serve(ctx, c, servers)
	}
	u := servers[args[1]]
	if u == nil {
		return errors.New("unknown server")
	}
	if args[0] == "login" {
		login, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		l, err := net.Listen("tcp", "127.0.0.1:43123")
		if err != nil {
			return errors.New("cannot listen on callback port")
		}
		if u.Login(login, l, os.Stdout) != nil {
			return errors.New("login failed")
		}
		fmt.Println("Login complete.")
		return nil
	}
	revoke, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	if u.Revoke(revoke) != nil {
		return errors.New("revocation failed")
	}
	fmt.Println("Revoked.")
	return nil
}

func serve(ctx context.Context, c config, servers map[string]*relay.Upstream) error {
	const serviceAccount = "/var/run/secrets/kubernetes.io/serviceaccount/"
	ca, err := os.ReadFile(serviceAccount + "ca.crt")
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		return errors.New("cannot load Kubernetes CA")
	}
	reviewer := relay.Reviewer{
		Client: &http.Client{CheckRedirect: relay.NoRedirect, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}},
		API:    "https://kubernetes.default.svc", TokenFile: serviceAccount + "token", Audience: c.Audience, House: c.House,
	}
	server := http.Server{
		Addr:              ":8443",
		Handler:           relay.Handler{Servers: servers, Check: reviewer.Check, Log: slog.New(slog.NewJSONHandler(os.Stderr, nil))},
		ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: time.Minute,
	}
	done := make(chan struct{})
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdown)
		close(done)
	}()
	if err := server.ListenAndServeTLS(c.TLSCert, c.TLSKey); !errors.Is(err, http.ErrServerClosed) {
		return errors.New("cannot serve HTTPS")
	}
	<-done
	return nil
}
