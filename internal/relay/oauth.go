package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

type OAuthConfig struct {
	ID               string   `json:"id"`
	URL              string   `json:"url"`
	Issuer           string   `json:"issuer"`
	AuthorizationURL string   `json:"authorization_url"`
	TokenURL         string   `json:"token_url"`
	RevokeURL        string   `json:"revoke_url"`
	RegistrationURL  string   `json:"registration_url,omitempty"`
	ClientFile       string   `json:"client_file,omitempty"`
	Scopes           []string `json:"scopes"`
	OfflineConsent   bool     `json:"offline_consent,omitempty"`
	Resource         bool     `json:"resource,omitempty"`
	ElicitationProbe bool     `json:"elicitation_probe,omitempty"`
}

func (u *OAuth) tools(ctx context.Context, c *call) ([]byte, *upstreamFailure) {
	token, err := u.Access(ctx, "")
	if err != nil {
		return nil, &upstreamFailure{reason: failureFrom(err, accessFailure)}
	}
	s := session{
		endpoint: &u.endpoint,
		authorize: func(req *http.Request, _ string) error {
			req.Header.Set("Authorization", "Bearer "+token)
			return nil
		},
		onUnauthorized: func(ctx context.Context) { _, _ = u.startAccess(ctx, token) },
	}
	if c != nil && u.config.ElicitationProbe {
		return s.probeCall(ctx, &c.toolParams)
	}
	return s.tools(ctx, c)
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

func (u *OAuth) grant(ctx context.Context, c oauthClient, fields url.Values) (string, error) {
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
	next := credential{c.ID, reply.Access, reply.Refresh, start.Add(time.Duration(reply.Expires) * time.Second)}
	if err := u.save(next); err != nil {
		return "", err
	}
	return next.Access, nil
}

type accessResult struct {
	token string
	err   error
}

func (u *OAuth) Access(ctx context.Context, rejected string) (string, error) {
	result, err := u.startAccess(ctx, rejected)
	if err != nil {
		return "", err
	}
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case r := <-result:
		return r.token, r.err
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
	result := make(chan accessResult, 1)
	if c.Access != rejected && time.Until(c.Expires) > time.Minute {
		_ = lock.Close()
		result <- accessResult{token: c.Access}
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
		token, err := u.grant(refresh, client, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {c.Refresh}})
		result <- accessResult{token, err}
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
