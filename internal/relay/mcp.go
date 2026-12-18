package relay

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

const StatelessProtocol = "2026-07-28"

const maxEnvelope = maxResponse + (64 << 10)

type failureReason string

const (
	accessFailure    failureReason = "access"
	transportFailure failureReason = "transport"
	timeoutFailure   failureReason = "timeout"
	unauthorized     failureReason = "unauthorized"
	httpStatus       failureReason = "http_status"
	contentType      failureReason = "content_type"
	tooLarge         failureReason = "too_large"
	invalidJSON      failureReason = "invalid_json"
	idMismatch       failureReason = "id_mismatch"
	rpcError         failureReason = "rpc_error"
	serverRequest    failureReason = "server_request"
	inputRequired    failureReason = "input_required"
	missingResponse  failureReason = "missing_response"
	invalidResponse  failureReason = "invalid_response"
)

type upstreamFailure struct {
	reason    failureReason
	status    int
	mediaType string
	rpcCode   *int
	method    string
}

func failureFrom(err error, fallback failureReason) failureReason {
	if errors.Is(err, errServiceToken) {
		return accessFailure
	}
	if errors.Is(err, errTooLarge) {
		return tooLarge
	}
	if e, ok := errors.AsType[net.Error](err); ok && e.Timeout() {
		return timeoutFailure
	}
	return fallback
}

type endpoint struct {
	url        string
	client     *http.Client
	background sync.WaitGroup
}

func (e *endpoint) Wait() { e.background.Wait() }

type session struct {
	*endpoint
	log            *slog.Logger
	authorize      func(*http.Request, string) error
	onUnauthorized func(context.Context)
	id, version    string
	seq            int
}

func (s *session) tools(ctx context.Context, c *call) ([]byte, *upstreamFailure) {
	if s.version != StatelessProtocol {
		defer s.close()
		if err := s.initialize(ctx); err != nil {
			return nil, err
		}
	}
	if c == nil {
		return s.list(ctx)
	}
	var result toolResult
	if err := s.send(ctx, "tools/call", rpcParams{toolParams: &c.toolParams}, &result); err != nil {
		return nil, err
	}
	return result.marshal()
}

type rpcParams struct {
	*toolParams
	RequestState    string            `json:"requestState,omitempty"`
	InputResponses  map[string]any    `json:"inputResponses,omitempty"`
	Cursor          string            `json:"cursor,omitempty"`
	Meta            map[string]any    `json:"_meta,omitempty"`
	ProtocolVersion string            `json:"protocolVersion,omitempty"`
	Capabilities    *struct{}         `json:"capabilities,omitempty"`
	ClientInfo      map[string]string `json:"clientInfo,omitempty"`
}

func clientInfo() map[string]string {
	return map[string]string{"name": "mcp-relay", "version": "1"}
}

func (s *session) initialize(ctx context.Context) *upstreamFailure {
	var init struct{ ProtocolVersion string }
	if err := s.send(ctx, "initialize", rpcParams{
		ProtocolVersion: "2025-11-25",
		Capabilities:    &struct{}{},
		ClientInfo:      clientInfo(),
	}, &init); err != nil {
		return err
	}
	switch init.ProtocolVersion {
	case "2025-11-25", "2025-06-18", "2025-03-26":
		s.version = init.ProtocolVersion
	default:
		return &upstreamFailure{reason: invalidResponse}
	}
	return s.send(ctx, "notifications/initialized", rpcParams{}, nil)
}

type callResult struct {
	toolResult
	prompt json.RawMessage
}

type toolResult struct {
	Content    json.RawMessage `json:"content"`
	Structured json.RawMessage `json:"structuredContent,omitempty"`
	IsError    *bool           `json:"isError,omitempty"`
}

func (result toolResult) marshal() ([]byte, *upstreamFailure) {
	if bytes.Equal(result.Structured, []byte("null")) {
		result.Structured = nil
	}
	if len(result.Content) == 0 || result.Content[0] != '[' || (len(result.Structured) > 0 && result.Structured[0] != '{') {
		return nil, &upstreamFailure{reason: invalidResponse}
	}
	data, err := json.Marshal(result)
	if err != nil {
		return nil, &upstreamFailure{reason: invalidResponse}
	}
	return data, nil
}

func (s *session) list(ctx context.Context) ([]byte, *upstreamFailure) {
	var out bytes.Buffer
	out.WriteString(`{"tools":[`)
	var params rpcParams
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
			return nil, &upstreamFailure{reason: invalidResponse}
		}
		if s.version == StatelessProtocol {
			s.warnHeaderTools(page.Tools)
		}
		if items := bytes.TrimSpace(page.Tools[1 : len(page.Tools)-1]); len(items) > 0 {
			if out.Len() > len(`{"tools":[`) {
				out.WriteByte(',')
			}
			if out.Len()+len(items)+2 > maxResponse {
				return nil, &upstreamFailure{reason: tooLarge}
			}
			out.Write(items)
		}
		if page.NextCursor == "" {
			out.WriteString("]}")
			return out.Bytes(), nil
		}
		cursor := sha256.Sum256([]byte(page.NextCursor))
		if seen[cursor] {
			return nil, &upstreamFailure{reason: invalidResponse}
		}
		seen[cursor] = true
		params.Cursor = page.NextCursor
	}
}

func hasHeaderAnnotation(schema map[string]any) bool {
	if _, ok := schema["x-mcp-header"]; ok {
		return true
	}
	properties, _ := schema["properties"].(map[string]any)
	for _, property := range properties {
		if child, ok := property.(map[string]any); ok && hasHeaderAnnotation(child) {
			return true
		}
	}
	return false
}

func (s *session) warnHeaderTools(data []byte) {
	var tools []struct {
		Name        string
		InputSchema map[string]any
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if decoder.Decode(&tools) != nil {
		return
	}
	for _, tool := range tools {
		if hasHeaderAnnotation(tool.InputSchema) {
			s.log.Warn("unsupported x-mcp-header", "tool", tool.Name)
		}
	}
}

type rpcRequest struct {
	JSONRPC string    `json:"jsonrpc"`
	ID      int       `json:"id,omitempty"`
	Method  string    `json:"method"`
	Params  rpcParams `json:"params"`
}

var unsafeName = regexp.MustCompile(`[^\x20-\x7e]|^ | $`)

func nameHeader(name string) string {
	if unsafeName.MatchString(name) || (strings.HasPrefix(name, "=?base64?") && strings.HasSuffix(name, "?=")) {
		return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(name)) + "?="
	}
	return name
}

func (s *session) request(ctx context.Context, method string, msg rpcRequest, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, s.url, body)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(req, msg.Method); err != nil {
		return nil, err
	}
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
	if s.version == StatelessProtocol {
		req.Header.Set("Mcp-Method", msg.Method)
		if msg.Params.toolParams != nil {
			req.Header.Set("Mcp-Name", nameHeader(msg.Params.Name))
		}
	}
	return s.client.Do(req)
}

func (s *session) close() {
	if s.id == "" {
		return
	}
	s.background.Go(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if res, err := s.request(cleanup, "DELETE", rpcRequest{}, nil); err == nil {
			_ = res.Body.Close()
		}
	})
}

func (s *session) send(ctx context.Context, method string, params rpcParams, out any) *upstreamFailure {
	if s.version == StatelessProtocol {
		params.Meta = map[string]any{
			"io.modelcontextprotocol/protocolVersion":    s.version,
			"io.modelcontextprotocol/clientInfo":         clientInfo(),
			"io.modelcontextprotocol/clientCapabilities": map[string]any{"elicitation": map[string]any{"form": struct{}{}}},
		}
	}
	message := rpcRequest{JSONRPC: "2.0", Method: method, Params: params}
	if out != nil {
		s.seq++
		message.ID = s.seq
	}
	data, err := json.Marshal(message)
	if err != nil {
		return &upstreamFailure{reason: invalidJSON}
	}
	requestCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	res, err := s.request(requestCtx, "POST", message, bytes.NewReader(data))
	if err != nil {
		return &upstreamFailure{reason: failureFrom(err, transportFailure)}
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode == 401 {
		s.id = ""
		if s.onUnauthorized != nil {
			s.onUnauthorized(ctx)
		}
		return &upstreamFailure{reason: unauthorized, status: res.StatusCode}
	}
	if res.StatusCode/100 != 2 {
		failure := &upstreamFailure{reason: httpStatus, status: res.StatusCode}
		budget := time.Second
		if deadline, ok := ctx.Deadline(); ok {
			budget = min(budget, time.Until(deadline)/2)
		}
		defer time.AfterFunc(budget, cancel).Stop()
		if detail := s.readResponse(res, &struct{}{}); detail != nil {
			failure.rpcCode = detail.rpcCode
		}
		return failure
	}
	if out == nil {
		return nil
	}
	if method == "initialize" {
		s.id = res.Header.Get("Mcp-Session-Id")
	}
	return s.readResponse(res, out)
}

func (s *session) readResponse(res *http.Response, out any) *upstreamFailure {
	media, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
	switch media {
	case "application/json":
		data, err := readBounded(res.Body, maxEnvelope)
		if err != nil {
			return &upstreamFailure{reason: failureFrom(err, transportFailure)}
		}
		return s.decode(data, out)
	case "text/event-stream":
		return s.event(res.Body, out)
	default:
		if !strings.Contains(media, "/") || len(media) > 255 {
			media = ""
		}
		return &upstreamFailure{reason: contentType, mediaType: media}
	}
}

func (s *session) decode(data []byte, out any) *upstreamFailure {
	var response struct {
		JSONRPC string
		ID      int `json:"id"`
		Result  json.RawMessage
		Error   json.RawMessage
	}
	if err := json.Unmarshal(data, &response); err != nil {
		if e, ok := errors.AsType[*json.UnmarshalTypeError](err); ok && e.Field == "id" {
			return &upstreamFailure{reason: idMismatch}
		}
		return &upstreamFailure{reason: invalidJSON}
	}
	if response.JSONRPC != "2.0" {
		return &upstreamFailure{reason: invalidResponse}
	}
	if len(response.Error) > 0 {
		var detail struct{ Code *int }
		if response.Error[0] != '{' || json.Unmarshal(response.Error, &detail) != nil {
			return &upstreamFailure{reason: invalidResponse}
		}
		return &upstreamFailure{reason: rpcError, rpcCode: detail.Code}
	}
	if response.ID != s.seq {
		return &upstreamFailure{reason: idMismatch}
	}
	if s.version == StatelessProtocol {
		var result struct{ ResultType string }
		if json.Unmarshal(response.Result, &result) != nil {
			return &upstreamFailure{reason: invalidResponse}
		}
		switch result.ResultType {
		case "", "complete":
		case string(inputRequired):
			if call, ok := out.(*callResult); ok {
				call.prompt = response.Result
				return nil
			}
			return &upstreamFailure{reason: inputRequired}
		default:
			return &upstreamFailure{reason: invalidResponse}
		}
	}
	if len(response.Result) == 0 || response.Result[0] != '{' || json.Unmarshal(response.Result, out) != nil {
		return &upstreamFailure{reason: invalidResponse}
	}
	return nil
}

var methodName = regexp.MustCompile(`^[a-zA-Z0-9_.$-]+(/[a-zA-Z0-9_.$-]+)*$`)

func (s *session) event(r io.Reader, out any) *upstreamFailure {
	stream := &io.LimitedReader{R: r, N: maxEnvelope}
	scanner := bufio.NewScanner(stream)
	scanner.Buffer(nil, maxEnvelope)
	failure := &upstreamFailure{reason: missingResponse}
	var data bytes.Buffer
	for scanner.Scan() {
		line := scanner.Bytes()
		if value, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			data.Write(value)
			data.WriteByte('\n')
		} else if len(line) == 0 {
			if len(bytes.TrimSpace(data.Bytes())) == 0 {
				data.Reset()
				continue
			}
			var msg struct {
				Method string
				ID     json.RawMessage
			}
			switch {
			case json.Unmarshal(data.Bytes(), &msg) != nil:
				if failure.reason != serverRequest {
					failure.reason = invalidJSON
				}
			case msg.Method == "":
				result := s.decode(data.Bytes(), out)
				if result != nil {
					result.method = failure.method
				}
				return result
			case msg.ID != nil && !bytes.Equal(msg.ID, []byte("null")):
				failure.reason = serverRequest
				if len(msg.Method) <= 128 && methodName.MatchString(msg.Method) {
					failure.method = msg.Method
				}
			}
			data.Reset()
		}
	}
	if stream.N == 0 {
		failure.reason = tooLarge
	} else if err := scanner.Err(); err != nil {
		failure.reason = failureFrom(err, transportFailure)
	}
	return failure
}
