package relay

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"time"
)

const maxEnvelope = maxResponse + (64 << 10)

var errProtocol = errors.New("invalid MCP response")

type session struct {
	upstream           *Upstream
	token, id, version string
	seq                int
}

func (u *Upstream) tools(ctx context.Context, params *toolParams) ([]byte, error) {
	token, err := u.Access(ctx, "")
	if err != nil {
		return nil, err
	}
	s := session{upstream: u, token: token}
	defer s.close()
	var init struct{ ProtocolVersion string }
	if err := s.send(ctx, "initialize", map[string]any{
		"protocolVersion": "2025-11-25",
		"capabilities":    struct{}{},
		"clientInfo":      map[string]string{"name": "mcp-relay", "version": "1"},
	}, &init); err != nil {
		return nil, err
	}
	switch init.ProtocolVersion {
	case "2025-11-25", "2025-06-18", "2025-03-26":
		s.version = init.ProtocolVersion
	default:
		return nil, errProtocol
	}
	if err := s.send(ctx, "notifications/initialized", struct{}{}, nil); err != nil {
		return nil, err
	}
	if params == nil {
		return s.list(ctx)
	}
	var result struct {
		Content    json.RawMessage `json:"content"`
		Structured json.RawMessage `json:"structuredContent,omitempty"`
		IsError    *bool           `json:"isError,omitempty"`
	}
	if err := s.send(ctx, "tools/call", params, &result); err != nil {
		return nil, err
	}
	if bytes.Equal(result.Structured, []byte("null")) {
		result.Structured = nil
	}
	if len(result.Content) == 0 || result.Content[0] != '[' || (len(result.Structured) > 0 && result.Structured[0] != '{') {
		return nil, errProtocol
	}
	return json.Marshal(result)
}

func (s *session) list(ctx context.Context) ([]byte, error) {
	var out bytes.Buffer
	out.WriteString(`{"tools":[`)
	params := map[string]string{}
	seen := map[[sha256.Size]byte]bool{}
	for {
		var page struct {
			Tools      json.RawMessage
			NextCursor string
		}
		if err := s.send(ctx, "tools/list", params, &page); err != nil {
			return nil, err
		}
		if len(page.Tools) < 2 || page.Tools[0] != '[' {
			return nil, errProtocol
		}
		if items := bytes.TrimSpace(page.Tools[1 : len(page.Tools)-1]); len(items) > 0 {
			if out.Len() > len(`{"tools":[`) {
				out.WriteByte(',')
			}
			if out.Len()+len(items)+2 > maxResponse {
				return nil, errTooLarge
			}
			out.Write(items)
		}
		if page.NextCursor == "" {
			out.WriteString("]}")
			return out.Bytes(), nil
		}
		cursor := sha256.Sum256([]byte(page.NextCursor))
		if seen[cursor] {
			return nil, errProtocol
		}
		seen[cursor] = true
		params["cursor"] = page.NextCursor
	}
}

func (s *session) request(ctx context.Context, method string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, s.upstream.config.URL, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Accept", "application/json, text/event-stream")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if s.id != "" {
		req.Header.Set("Mcp-Session-Id", s.id)
	}
	if s.version != "" {
		req.Header.Set("MCP-Protocol-Version", s.version)
	}
	return s.upstream.client.Do(req)
}

func (s *session) close() {
	if s.id == "" {
		return
	}
	s.upstream.background.Go(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if res, err := s.request(cleanup, "DELETE", nil); err == nil {
			_ = res.Body.Close()
		}
	})
}

func (s *session) send(ctx context.Context, method string, params, out any) error {
	message := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
	if out != nil {
		s.seq++
		message["id"] = s.seq
	}
	data, err := json.Marshal(message)
	if err != nil {
		return err
	}
	res, err := s.request(ctx, "POST", bytes.NewReader(data))
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode == 401 {
		s.id = ""
		_, _ = s.upstream.startAccess(ctx, s.token)
		return errors.New("MCP unauthorized")
	}
	if res.StatusCode/100 != 2 {
		return errors.New("MCP request failed")
	}
	if out == nil {
		return nil
	}
	if method == "initialize" {
		s.id = res.Header.Get("Mcp-Session-Id")
	}
	media, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
	switch media {
	case "application/json":
		data, err = readBounded(res.Body, maxEnvelope)
	case "text/event-stream":
		data, err = event(io.LimitReader(res.Body, maxEnvelope))
	default:
		return errProtocol
	}
	if err != nil {
		return err
	}
	var response struct {
		JSONRPC string
		ID      int
		Result  json.RawMessage
		Error   json.RawMessage
	}
	if json.Unmarshal(data, &response) != nil || response.JSONRPC != "2.0" || response.ID != s.seq {
		return errProtocol
	}
	if response.Error != nil || len(response.Result) == 0 || response.Result[0] != '{' {
		return errProtocol
	}
	return json.Unmarshal(response.Result, out)
}

func event(r io.Reader) ([]byte, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(nil, maxEnvelope)
	var data bytes.Buffer
	for scanner.Scan() {
		line := scanner.Bytes()
		if value, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			data.Write(value)
			data.WriteByte('\n')
		} else if len(line) == 0 && data.Len() > 0 {
			var msg struct{ Method string }
			if json.Unmarshal(data.Bytes(), &msg) == nil && msg.Method == "" {
				return data.Bytes(), nil
			}
			data.Reset()
		}
	}
	return nil, errProtocol
}
