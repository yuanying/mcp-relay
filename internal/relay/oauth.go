package relay

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

type OAuthConfig struct {
	House            string   `json:"-"`
	ID               string   `json:"id"`
	URL              string   `json:"url"`
	Protocol         string   `json:"protocol,omitempty"`
	Issuer           string   `json:"issuer"`
	AuthorizationURL string   `json:"authorization_url"`
	TokenURL         string   `json:"token_url"`
	RevokeURL        string   `json:"revoke_url"`
	RegistrationURL  string   `json:"registration_url,omitempty"`
	ClientFile       string   `json:"client_file,omitempty"`
	Scopes           []string `json:"scopes"`
	OfflineConsent   bool     `json:"offline_consent,omitempty"`
	Resource         bool     `json:"resource,omitempty"`
}

func (u *OAuth) tools(ctx context.Context, c *call, log *slog.Logger) (toolReply, *upstreamFailure) {
	access, err := u.access(ctx, "")
	if err != nil {
		return toolReply{}, &upstreamFailure{reason: failureFrom(err, accessFailure)}
	}
	s := u.session(access.token, log)
	if c == nil || s.version != StatelessProtocol {
		data, failure := s.tools(ctx, c)
		return toolReply{data: data}, failure
	}
	var result callResult
	if failure := s.send(ctx, "tools/call", rpcParams{toolParams: &c.toolParams}, &result); failure != nil {
		return toolReply{}, failure
	}
	if result.prompt != nil {
		return u.savePrompt(c.toolParams, access.loginID, result.prompt)
	}
	data, failure := result.marshal()
	return toolReply{data: data}, failure
}

func (u *OAuth) session(token string, log *slog.Logger) session {
	return session{
		endpoint: &u.endpoint,
		version:  u.config.Protocol,
		log:      log,
		authorize: func(req *http.Request, _ string) error {
			req.Header.Set("Authorization", "Bearer "+token)
			return nil
		},
		onUnauthorized: func(ctx context.Context) { _, _ = u.startAccess(ctx, token) },
	}
}

type oauthClient struct {
	ID     string `json:"client_id"`
	Secret string `json:"client_secret"`
}

func (u *OAuth) registeredClient(id string) (oauthClient, error) {
	if u.config.ClientFile == "" {
		return oauthClient{ID: id}, nil
	}
	data, err := os.ReadFile(u.config.ClientFile)
	if err != nil {
		return oauthClient{}, err
	}
	var c oauthClient
	if json.Unmarshal(data, &c) != nil || c.ID == "" || c.Secret == "" || (id != "" && id != c.ID) {
		return oauthClient{}, errors.New("invalid OAuth client")
	}
	return c, nil
}

func (u *OAuth) form(ctx context.Context, endpoint string, c oauthClient, fields url.Values, out any) error {
	fields.Set("client_id", c.ID)
	if c.Secret != "" {
		fields.Set("client_secret", c.Secret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(fields.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return exchange(u.client, req, out)
}

func (u *OAuth) grant(ctx context.Context, c oauthClient, loginID string, fields url.Values) (string, error) {
	var reply struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
		Expires int64  `json:"expires_in"`
	}
	if u.config.Resource {
		fields.Set("resource", u.config.URL)
	}
	start := time.Now()
	if err := u.form(ctx, u.config.TokenURL, c, fields, &reply); err != nil {
		return "", err
	}
	if reply.Refresh == "" {
		reply.Refresh = fields.Get("refresh_token")
	}
	if reply.Access == "" || reply.Refresh == "" || reply.Expires <= 0 {
		return "", errors.New("incomplete token pair")
	}
	next := credential{ClientID: c.ID, Access: reply.Access, Refresh: reply.Refresh, Expires: start.Add(time.Duration(reply.Expires) * time.Second), LoginID: loginID}
	if err := u.save(next); err != nil {
		return "", err
	}
	return next.Access, nil
}

type accessResult struct {
	token, loginID string
	err            error
}

func (u *OAuth) Access(ctx context.Context, rejected string) (string, error) {
	r, err := u.access(ctx, rejected)
	return r.token, err
}

func (u *OAuth) access(ctx context.Context, rejected string) (accessResult, error) {
	result, err := u.startAccess(ctx, rejected)
	if err != nil {
		return accessResult{}, err
	}
	select {
	case <-ctx.Done():
		return accessResult{}, ctx.Err()
	case r := <-result:
		return r, r.err
	}
}

func (u *OAuth) startAccess(ctx context.Context, rejected string) (<-chan accessResult, error) {
	lock, err := u.lock(ctx)
	if err != nil {
		return nil, err
	}
	c, err := u.load()
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	if c.LoginID == "" && u.config.Protocol == StatelessProtocol {
		c.LoginID = rand.Text()
		if err := u.save(c); err != nil {
			_ = lock.Close()
			return nil, err
		}
	}
	result := make(chan accessResult, 1)
	if c.Access != rejected && time.Until(c.Expires) > time.Minute {
		_ = lock.Close()
		result <- accessResult{token: c.Access, loginID: c.LoginID}
		return result, nil
	}
	u.background.Go(func() {
		defer func() { _ = lock.Close() }()
		refresh, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		client, err := u.registeredClient(c.ClientID)
		if err != nil {
			result <- accessResult{err: err}
			return
		}
		token, err := u.grant(refresh, client, c.LoginID, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {c.Refresh}})
		result <- accessResult{token: token, loginID: c.LoginID, err: err}
	})
	return result, nil
}

func (u *OAuth) Revoke(ctx context.Context) error {
	lock, err := u.lock(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	c, err := u.load()
	if err != nil {
		return err
	}
	client, err := u.registeredClient(c.ClientID)
	if err != nil {
		return err
	}
	if u.config.RegistrationURL != "" {
		if err := u.form(ctx, u.config.RevokeURL, client, url.Values{"token": {c.Access}, "token_type_hint": {"access_token"}}, nil); err != nil {
			return err
		}
	}
	if err := u.form(ctx, u.config.RevokeURL, client, url.Values{"token": {c.Refresh}, "token_type_hint": {"refresh_token"}}, nil); err != nil {
		return err
	}
	if err := os.Remove(u.file); err != nil {
		return err
	}
	return u.syncDir()
}
