package relay

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

func (u *OAuth) loginClient(ctx context.Context, redirect string) (oauthClient, error) {
	if u.config.RegistrationURL == "" {
		return u.registeredClient("")
	}
	payload, err := json.Marshal(map[string]any{
		"client_name": "mcp-relay", "redirect_uris": []string{redirect},
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
		"token_endpoint_auth_method": "none", "scope": strings.Join(u.config.Scopes, " "),
	})
	if err != nil {
		return oauthClient{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.config.RegistrationURL, bytes.NewReader(payload))
	if err != nil {
		return oauthClient{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	var c oauthClient
	if err := exchange(u.client, req, &c); err != nil {
		return oauthClient{}, err
	}
	if c.ID == "" || c.Secret != "" {
		return oauthClient{}, errors.New("expected public client")
	}
	return c, nil
}

func (u *OAuth) Login(ctx context.Context, l net.Listener, output io.Writer) error {
	defer func() { _ = l.Close() }()
	host := l.Addr().String()
	redirect := "http://" + host + "/callback"
	c, err := u.loginClient(ctx, redirect)
	if err != nil {
		return err
	}
	verifier := rand.Text() + rand.Text()
	hash := sha256.Sum256([]byte(verifier))
	state := rand.Text()
	q := url.Values{
		"response_type": {"code"}, "client_id": {c.ID}, "redirect_uri": {redirect}, "state": {state},
		"scope": {strings.Join(u.config.Scopes, " ")}, "code_challenge_method": {"S256"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(hash[:])},
	}
	if u.config.OfflineConsent {
		q.Set("access_type", "offline")
		q.Set("prompt", "consent")
	}
	if u.config.Resource {
		q.Set("resource", u.config.URL)
	}
	code, err := authorize(ctx, l, output, u.config.AuthorizationURL+"?"+q.Encode(), state, u.config.Issuer)
	if err != nil {
		return err
	}
	lock, err := u.lock(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	_, err = u.grant(ctx, c, rand.Text(), url.Values{"grant_type": {"authorization_code"}, "redirect_uri": {redirect}, "code": {code}, "code_verifier": {verifier}})
	return err
}

func authorize(ctx context.Context, l net.Listener, output io.Writer, target, state, issuer string) (string, error) {
	codes := make(chan string, 1)
	host := l.Addr().String()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if r.Method != "GET" || r.Host != host {
			w.WriteHeader(400)
			return
		}
		if r.URL.Path == "/login" {
			w.Header().Set("Location", target)
			w.WriteHeader(302)
			return
		}
		q := r.URL.Query()
		if r.URL.Path != "/callback" || q.Get("state") != state || (q.Has("iss") && q.Get("iss") != issuer) {
			w.WriteHeader(400)
			return
		}
		code := q.Get("code")
		if q.Has("error") {
			code = ""
		}
		_, _ = io.WriteString(w, "Check the result in your terminal.")
		select {
		case codes <- code:
		default:
		}
	})
	srv := http.Server{Handler: handler, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second, ErrorLog: log.New(io.Discard, "", 0)}
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(l) }()
	defer func() { _ = srv.Close() }()
	_, _ = fmt.Fprintf(output, "Open http://%s/login\n", host)
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case err := <-failed:
		return "", err
	case code := <-codes:
		_ = srv.Shutdown(ctx)
		if code == "" {
			return "", errors.New("authorization denied")
		}
		return code, nil
	}
}
