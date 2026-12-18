package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/yuanying/mcp-relay/internal/relay"
)

type config struct {
	Audience string  `json:"audience"`
	House    string  `json:"house"`
	TLSCert  string  `json:"tls_cert"`
	TLSKey   string  `json:"tls_key"`
	KeyFile  string  `json:"key_file"`
	DataDir  string  `json:"data_dir"`
	Servers  servers `json:"servers"`
}

type servers struct {
	oauth    []relay.OAuthConfig
	internal []internalServer
}

type internalServer struct {
	ID        string `json:"id"`
	URL       string `json:"url"`
	TokenFile string `json:"token_file"`
	CAFile    string `json:"ca_file"`
}

type serverKind string

const (
	oauth    serverKind = "oauth"
	internal serverKind = "internal"
)

type serverHeader struct {
	Kind *serverKind `json:"kind"`
}

func (s *servers) UnmarshalJSON(data []byte) error {
	var entries []json.RawMessage
	if err := json.Unmarshal(data, &entries); err != nil {
		return err
	}
	for _, entry := range entries {
		header := serverHeader{Kind: new(oauth)}
		if err := json.Unmarshal(entry, &header); err != nil || header.Kind == nil {
			return errors.New("invalid server kind")
		}
		d := json.NewDecoder(bytes.NewReader(entry))
		d.DisallowUnknownFields()
		switch *header.Kind {
		case oauth:
			var cfg struct {
				serverHeader
				relay.OAuthConfig
			}
			if err := d.Decode(&cfg); err != nil {
				return err
			}
			s.oauth = append(s.oauth, cfg.OAuthConfig)
		case internal:
			var cfg struct {
				serverHeader
				internalServer
			}
			if err := d.Decode(&cfg); err != nil {
				return err
			}
			s.internal = append(s.internal, cfg.internalServer)
		default:
			return errors.New("unknown server kind")
		}
	}
	return nil
}

var serviceHost = regexp.MustCompile(`^([a-z0-9-]+\.)+svc(\.cluster\.local)?$`)

func validURL(raw string, allowServiceHTTP bool) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.ContainsAny(raw, "?#") {
		return false
	}
	return u.Scheme == "https" || (allowServiceHTTP && u.Scheme == "http" && serviceHost.MatchString(strings.ToLower(u.Hostname())))
}

func (c config) valid() bool {
	house := regexp.MustCompile(`^system:serviceaccount:[a-z0-9-]+:[a-z0-9.-]+$`)
	id := regexp.MustCompile(`^[a-z][a-z0-9]*$`)
	if strings.TrimSpace(c.Audience) == "" || !house.MatchString(c.House) || len(c.Servers.oauth)+len(c.Servers.internal) == 0 {
		return false
	}
	if !filepath.IsAbs(c.TLSCert) || !filepath.IsAbs(c.TLSKey) {
		return false
	}
	if len(c.Servers.oauth) > 0 && (!filepath.IsAbs(c.DataDir) || !filepath.IsAbs(c.KeyFile)) {
		return false
	}
	seen := map[string]bool{}
	for _, s := range c.Servers.internal {
		if !id.MatchString(s.ID) || seen[s.ID] || !filepath.IsAbs(s.TokenFile) || !validURL(s.URL, s.CAFile == "") {
			return false
		}
		if s.CAFile != "" && !filepath.IsAbs(s.CAFile) {
			return false
		}
		seen[s.ID] = true
	}
	for _, s := range c.Servers.oauth {
		if !id.MatchString(s.ID) || seen[s.ID] || len(s.Scopes) == 0 {
			return false
		}
		if s.Protocol != "" && s.Protocol != relay.StatelessProtocol {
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
			if !validURL(raw, false) {
				return false
			}
		}
	}
	return true
}

func (c config) openServers() (map[string]relay.Upstream, error) {
	upstreams := map[string]relay.Upstream{}
	for _, s := range c.Servers.internal {
		transport := &http.Transport{}
		if s.CAFile != "" {
			cfg, err := loadCA(s.CAFile)
			if err != nil {
				return nil, errors.New("cannot load internal service CA")
			}
			transport.TLSClientConfig = cfg
		}
		client := &http.Client{Transport: transport, CheckRedirect: relay.NoRedirect}
		upstreams[s.ID] = relay.NewInternal(s.URL, s.TokenFile, client)
	}
	if len(c.Servers.oauth) == 0 {
		return upstreams, nil
	}
	key, err := os.ReadFile(c.KeyFile)
	if err != nil {
		return nil, errors.New("cannot read encryption key")
	}
	if os.MkdirAll(c.DataDir, 0700) != nil {
		return nil, errors.New("cannot create grant directory")
	}
	client := &http.Client{CheckRedirect: relay.NoRedirect}
	for _, s := range c.Servers.oauth {
		s.House = c.House
		u, err := relay.Open(s, c.DataDir, key, client)
		if err != nil {
			return nil, errors.New("cannot initialize encrypted storage")
		}
		upstreams[s.ID] = u
	}
	return upstreams, nil
}
