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
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/yuanying/mcp-relay/internal/relay"
)

var version = "dev"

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
	servers, err := c.openServers()
	if err != nil {
		return err
	}
	if serving {
		return serve(ctx, c, servers)
	}
	server := servers[args[1]]
	if server == nil {
		return errors.New("unknown server")
	}
	u, ok := server.(*relay.OAuth)
	if !ok {
		return errors.New("login and revoke require an OAuth server")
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

func loadCA(path string) (*tls.Config, error) {
	ca, err := os.ReadFile(path)
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("cannot load CA")
	}
	return &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}, nil
}

func serve(ctx context.Context, c config, servers map[string]relay.Upstream) error {
	defer func() {
		for _, u := range servers {
			u.Wait()
		}
	}()
	const serviceAccount = "/var/run/secrets/kubernetes.io/serviceaccount/"
	tlsConfig, err := loadCA(serviceAccount + "ca.crt")
	if err != nil {
		return errors.New("cannot load Kubernetes CA")
	}
	reviewer := relay.Reviewer{
		Client: &http.Client{CheckRedirect: relay.NoRedirect, Transport: &http.Transport{TLSClientConfig: tlsConfig}},
		API:    "https://kubernetes.default.svc", TokenFile: serviceAccount + "token", Audience: c.Audience, House: c.House,
	}
	cert, err := tls.LoadX509KeyPair(c.TLSCert, c.TLSKey)
	if err != nil {
		return errors.New("cannot load HTTPS certificate")
	}
	listener, err := net.Listen("tcp", ":8443")
	if err != nil {
		return errors.New("cannot listen on HTTPS port")
	}
	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	for _, upstream := range servers {
		if u, ok := upstream.(*relay.OAuth); ok {
			u.RecoverApprovals(logger)
		}
	}
	server := http.Server{
		TLSConfig:         &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
		Handler:           relay.Handler{Servers: servers, Check: reviewer.Check, Log: logger},
		ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: time.Minute,
	}
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = server.Shutdown(context.Background())
		close(done)
	})
	err = server.ServeTLS(listener, "", "")
	if stop() {
		_ = server.Shutdown(context.Background())
	} else {
		<-done
	}
	if !errors.Is(err, http.ErrServerClosed) {
		return errors.New("cannot serve HTTPS")
	}
	return nil
}
