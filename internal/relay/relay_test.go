package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const callBody = `{"resident_id":"fern","room_id":"office","name":"create","arguments":{"note":"private-note"}}`

func TestTimeoutDuringReviewReturnsGatewayTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := Handler{Log: slog.New(slog.DiscardHandler), Check: func(ctx context.Context, header string) int {
			<-ctx.Done()
			return 503
		}}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/servers/test/tools/list", nil))
		if w.Code != 504 {
			t.Fatalf("got %d, want 504", w.Code)
		}
	})
}

func TestRejectedRequestsNeverReachMCP(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("reached MCP") }))
	defer upstream.Close()
	u := authorized(t, upstream)
	for _, tc := range []struct {
		name, path, body string
		auth, want       int
	}{
		{"missing bearer", "test/tools/list", "{}", 401, 401},
		{"not house", "test/tools/call", callBody, 403, 403},
		{"review failed", "test/tools/call", callBody, 503, 503},
		{"unknown server", "wrong/tools/list", "{}", 200, 404},
		{"no resident", "test/tools/call", `{"room_id":"room","name":"tool","arguments":{}}`, 200, 400},
		{"no room", "test/tools/call", `{"resident_id":"user","name":"tool","arguments":{}}`, 200, 400},
		{"no tool", "test/tools/call", `{"resident_id":"user","room_id":"room","arguments":{}}`, 200, 400},
		{"no arguments", "test/tools/call", `{"resident_id":"user","room_id":"room","name":"tool"}`, 200, 400},
		{"null arguments", "test/tools/call", strings.Replace(callBody, `{"note":"private-note"}`, "null", 1), 200, 400},
		{"list never invokes tools", "test/tools/list", callBody, 200, 400},
		{"oversize", "test/tools/list", "{}" + strings.Repeat(" ", 65535), 200, 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := Handler{Servers: map[string]Upstream{"test": u}, Check: func(context.Context, string) int { return tc.auth }, Log: slog.New(slog.DiscardHandler)}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/servers/"+tc.path, strings.NewReader(tc.body)))
			if w.Code != tc.want {
				t.Fatalf("got %d, want %d", w.Code, tc.want)
			}
		})
	}
}

func authorized(t *testing.T, s *httptest.Server) *OAuth {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/client", []byte(`{"client_id":"registered","client_secret":"client-secret"}`), 0600); err != nil {
		t.Fatal(err)
	}
	u, err := Open(OAuthConfig{ID: "test", URL: s.URL + "/mcp", TokenURL: s.URL + "/token", ClientFile: dir + "/client"}, dir, make([]byte, 32), s.Client())
	if err != nil {
		t.Fatal(err)
	}
	if err := u.save(credential{"registered", "access-secret", "refresh-secret", time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(u.Wait)
	return u
}

func request(t *testing.T, u Upstream, op, body string) (*httptest.ResponseRecorder, string) {
	t.Helper()
	var logs bytes.Buffer
	h := Handler{Servers: map[string]Upstream{"test": u}, Check: func(ctx context.Context, header string) int {
		if header != "Bearer house-secret" {
			return 401
		}
		if d, ok := ctx.Deadline(); !ok || time.Until(d) > 25*time.Second {
			t.Error("TokenReview outside deadline")
		}
		return 200
	}, Log: slog.New(slog.NewJSONHandler(&logs, nil))}
	w := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/v1/servers/test/tools/"+op, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer house-secret")
	r.Header.Set("Cookie", "private-cookie")
	h.ServeHTTP(w, r)
	return w, logs.String()
}

type rpc struct {
	ID     int
	Method string
	Params json.RawMessage
}

func fakeMCP(t *testing.T, tools func(http.ResponseWriter, *http.Request, rpc)) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			tools(w, r, rpc{})
			return
		}
		if r.URL.Path != "/mcp" || r.Header.Get("Authorization") != "Bearer access-secret" || r.Header.Get("Cookie") != "" {
			t.Error("bad upstream request")
		}
		var msg rpc
		if r.Method != "DELETE" && json.NewDecoder(r.Body).Decode(&msg) != nil {
			t.Error("bad JSON-RPC")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if msg.Method == "initialize" {
			w.Header().Set("Mcp-Session-Id", "session")
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"fake","version":"1"}}}`, msg.ID)
			return
		}
		if r.Header.Get("Mcp-Session-Id") != "session" || r.Header.Get("MCP-Protocol-Version") != "2025-06-18" {
			t.Error("lost negotiated session")
		}
		if r.Method == "DELETE" || msg.Method == "notifications/initialized" {
			w.WriteHeader(202)
			return
		}
		tools(w, r, msg)
	}))
	t.Cleanup(s.Close)
	return s
}

func TestListCombinesPagesAcrossEventStreamAndJSON(t *testing.T) {
	s := fakeMCP(t, func(w http.ResponseWriter, r *http.Request, msg rpc) {
		if msg.Method != "tools/list" {
			t.Error("expected list")
		}
		switch string(msg.Params) {
		case "{}":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, "event: message\ndata: "+`{"jsonrpc":"2.0","id":%d,"result":{"tools":[{"name":"a","inputSchema":{}}],"nextCursor":"next"}}`+"\n\n", msg.ID)
		case `{"cursor":"next"}`:
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"tools":[{"name":"b","inputSchema":{}}]}}`, msg.ID)
		default:
			t.Error("wrong cursor")
		}
	})
	w, _ := request(t, authorized(t, s), "list", "{}")
	if w.Code != 200 || w.Body.String() != `{"tools":[{"name":"a","inputSchema":{}},{"name":"b","inputSchema":{}}]}` {
		t.Fatalf("list %d %s", w.Code, w.Body)
	}
}

func TestListRejectsCombinedResponseAboveEightMiB(t *testing.T) {
	s := fakeMCP(t, func(w http.ResponseWriter, r *http.Request, msg rpc) {
		next := ""
		if string(msg.Params) == "{}" {
			next = `,"nextCursor":"next"`
		}
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"tools":[{"name":"a","description":"%s"}]%s}}`, msg.ID, strings.Repeat("a", 4<<20), next)
	})
	w, logs := request(t, authorized(t, s), "list", "{}")
	checkFailure(t, w, logs, "too_large")
}

func TestOAuthCallForwardsOnlyToolParamsAndAuditsOnlyIdentity(t *testing.T) {
	const result = `{"content":[{"type":"text","text":"private-result"}],"structuredContent":{"ok":false},"isError":true}`
	s := fakeMCP(t, func(w http.ResponseWriter, r *http.Request, msg rpc) {
		if r.Header.Values("Kutara-Resident") != nil || r.Header.Values("Kutara-Room") != nil {
			t.Error("sent house identity to OAuth upstream")
		}
		if msg.Method != "tools/call" || string(msg.Params) != `{"name":"create","arguments":{"note":"private-note"}}` {
			t.Errorf("wrong tool params %s", msg.Params)
		}
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":%s}`, msg.ID, result)
	})
	w, logs := request(t, authorized(t, s), "call", callBody)
	if w.Code != 200 || w.Body.String() != result {
		t.Fatalf("lost tool error: %d %s", w.Code, w.Body)
	}
	if !strings.Contains(logs, "fern") || !strings.Contains(logs, "office") || strings.Contains(logs, "private-") || strings.Contains(logs, "secret") {
		t.Fatalf("bad audit: %s", logs)
	}
}

func checkFailure(t *testing.T, w *httptest.ResponseRecorder, logs, reason string) map[string]any {
	t.Helper()
	if w.Code != 502 || w.Body.Len() != 0 {
		t.Fatalf("returned %d with %d bytes", w.Code, w.Body.Len())
	}
	var record map[string]any
	if json.Unmarshal([]byte(logs), &record) != nil || record["reason"] != reason || strings.Contains(logs, "private-") || strings.Contains(logs, "secret") {
		t.Fatalf("want %s without private data, got %s", reason, logs)
	}
	return record
}

func TestMissingServiceTokenFailsWithoutContactingUpstreamOrLoggingSecrets(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("contacted upstream without a service token")
	}))
	defer s.Close()
	u := NewInternal(s.URL, t.TempDir()+"/private-token", s.Client())
	w, logs := request(t, u, "call", callBody)
	checkFailure(t, w, logs, "access")
}

func TestProbeUsesExistingGrantToRequestFormOnceAndLogsOnlyApprovalIdentifiers(t *testing.T) {
	calls := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var msg rpc
		if r.Method != "POST" || r.Header.Get("MCP-Protocol-Version") != "2026-07-28" || r.Header.Get("Mcp-Session-Id") != "" ||
			json.NewDecoder(r.Body).Decode(&msg) != nil || msg.Method != "tools/call" {
			t.Error("expected a stateless tools/call")
			w.WriteHeader(400)
			return
		}
		var params struct {
			Name      string
			Arguments json.RawMessage
			Meta      map[string]json.RawMessage `json:"_meta"`
		}
		if json.Unmarshal(msg.Params, &params) != nil || params.Name != "create" || string(params.Arguments) != `{"note":"private-note"}` ||
			string(params.Meta["io.modelcontextprotocol/protocolVersion"]) != `"2026-07-28"` ||
			string(params.Meta["io.modelcontextprotocol/clientInfo"]) != `{"name":"mcp-relay","version":"1"}` ||
			string(params.Meta["io.modelcontextprotocol/clientCapabilities"]) != `{"elicitation":{"form":{}}}` {
			t.Error("missing tool arguments or form capability")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{
			"resultType":"input_required","requestState":"private-state",
			"inputRequests":{"approval_choice":{"method":"elicitation/create","params":{
				"mode":"form","message":"private-prompt","requestedSchema":{"properties":{"approval_choice":{
					"title":"private-title","enum":["ALLOW_ONCE","ALLOW_TOOL_ALWAYS","DENY_ONCE","private-value"],"enumNames":["private-label"]
				}}}
			}}}
		}}`, msg.ID)
	}))
	defer s.Close()
	cfg := authorized(t, s).config
	if err := json.Unmarshal([]byte(`{"elicitation_probe":true}`), &cfg); err != nil {
		t.Fatal(err)
	}
	u, err := Open(cfg, filepath.Dir(cfg.ClientFile), make([]byte, 32), s.Client())
	if err != nil {
		t.Fatal(err)
	}
	w, logs := request(t, u, "call", callBody)
	u.Wait()
	if calls != 1 {
		t.Fatalf("expected one request without an answer, got %d", calls)
	}
	record := checkFailure(t, w, logs, "input_required")
	if record["result_type"] != "input_required" || record["has_request_state"] != true ||
		!strings.Contains(logs, `"input_keys":["approval_choice"]`) || !strings.Contains(logs, `"choices":["ALLOW_ONCE","ALLOW_TOOL_ALWAYS","DENY_ONCE"]`) {
		t.Fatalf("missing approval details: %s", logs)
	}
}

func TestProbeReturnsSuccessfulToolResultWithoutResultType(t *testing.T) {
	const result = `{"content":[{"type":"text","text":"no events"}]}`
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg rpc
		if json.NewDecoder(r.Body).Decode(&msg) != nil {
			t.Error("bad JSON-RPC")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":%s}`, msg.ID, result)
	}))
	defer s.Close()
	u := authorized(t, s)
	u.config.ElicitationProbe = true
	w, _ := request(t, u, "call", `{"resident_id":"fern","room_id":"office","name":"list_events","arguments":{}}`)
	if w.Code != 200 || w.Body.String() != result {
		t.Fatalf("lost tool result: %d %s", w.Code, w.Body)
	}
}

func TestCallLogsOnlyNumericRPCErrorCode(t *testing.T) {
	s := fakeMCP(t, func(w http.ResponseWriter, r *http.Request, msg rpc) {
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"error":{"code":-32602,"message":"private-message","data":{"token":"secret"}}}`, msg.ID)
	})
	w, logs := request(t, authorized(t, s), "call", callBody)
	if checkFailure(t, w, logs, "rpc_error")["rpc_code"] != -32602.0 {
		t.Fatalf("missing numeric code: %s", logs)
	}
}

func TestCallLogsServerMethodWhenStreamEndsWithoutResult(t *testing.T) {
	s := fakeMCP(t, func(w http.ResponseWriter, r *http.Request, msg rpc) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"jsonrpc":"2.0","id":"private-id","method":"elicitation/create","params":{"message":"private-prompt"}}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"jsonrpc":"2.0","method":"notifications/progress"}`+"\n\n")
	})
	w, logs := request(t, authorized(t, s), "call", callBody)
	if checkFailure(t, w, logs, "server_request")["method"] != "elicitation/create" {
		t.Fatalf("missing server method: %s", logs)
	}
}

func TestCallAcceptsResultAfterServerRequest(t *testing.T) {
	s := fakeMCP(t, func(w http.ResponseWriter, r *http.Request, msg rpc) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n\n")
		_, _ = fmt.Fprintf(w, `data: {"jsonrpc":"2.0","id":%d,"result":{"content":[]}}`+"\n\n", msg.ID)
	})
	w, logs := request(t, authorized(t, s), "call", callBody)
	if w.Code != 200 || w.Body.String() != `{"content":[]}` || strings.Contains(logs, `"reason"`) || strings.Contains(logs, "ping") {
		t.Fatalf("status %d log %s", w.Code, logs)
	}
}

func TestListLogsFailureWithoutUpstreamBodyOrHeaders(t *testing.T) {
	for _, tc := range []struct {
		name                        string
		status                      int
		media, body, reason, detail string
	}{
		{"HTTP status", 429, "text/plain", "private-body", "http_status", ""},
		{
			"HTTP error with JSON-RPC code", 400, "application/json",
			`{"jsonrpc":"2.0","id":2,"error":{"code":-32021,"message":"private-message","data":"private-data"}}`,
			"http_status", `"rpc_code":-32021`,
		},
		{
			"HTTP error with SSE code only", 400, "text/event-stream",
			`data: {"jsonrpc":"2.0","id":1,"method":"private-method"}` + "\n\n" +
				`data: {"jsonrpc":"2.0","id":2,"error":{"code":-32602,"message":"private-message"}}` + "\n\n",
			"http_status", `"rpc_code":-32602`,
		},
		{"media type without parameters", 200, "text/html; boundary=private-boundary", "private-body", "content_type", `"media_type":"text/html"`},
		{"invalid media type", 200, "private-header", "private-body", "content_type", ""},
		{"invalid method name", 200, "text/event-stream", `data: {"jsonrpc":"2.0","id":1,"method":"Bearer private-token"}` + "\n\n", "server_request", ""},
		{"id mismatch", 200, "application/json", `{"jsonrpc":"2.0","id":99,"result":{"tools":[]}}`, "id_mismatch", ""},
		{"a later id does not repair a string id", 200, "application/json", `{"jsonrpc":"2.0","id":"private-id","id":2,"result":{"tools":[]}}`, "id_mismatch", ""},
		{"invalid JSON", 200, "application/json", `{"private-body":`, "invalid_json", ""},
		{"null error is not an RPC error", 200, "application/json", `{"jsonrpc":"2.0","id":2,"result":{"tools":[]},"error":null}`, "invalid_response", ""},
		{"empty reconnect event without a result", 200, "text/event-stream", "id: 1\ndata:\n\n", "missing_response", ""},
		{"notification is not a request", 200, "text/event-stream", `data: {"jsonrpc":"2.0","method":"notifications/private-progress"}` + "\n\n", "missing_response", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fakeMCP(t, func(w http.ResponseWriter, r *http.Request, msg rpc) {
				w.Header().Set("Content-Type", tc.media)
				w.Header().Set("Set-Cookie", "private-cookie")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			w, logs := request(t, authorized(t, s), "list", "{}")
			record := checkFailure(t, w, logs, tc.reason)
			if tc.status/100 != 2 && record["upstream_status"] != float64(tc.status) {
				t.Fatalf("missing upstream status %d: %s", tc.status, logs)
			}
			if !strings.Contains(logs, tc.detail) {
				t.Fatalf("missing %s: %s", tc.detail, logs)
			}
		})
	}
}

func TestListLogsTransportFailureForTruncatedStream(t *testing.T) {
	s := fakeMCP(t, func(w http.ResponseWriter, r *http.Request, msg rpc) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Length", "100")
		_, _ = io.WriteString(w, "data: private-partial")
	})
	w, logs := request(t, authorized(t, s), "list", "{}")
	checkFailure(t, w, logs, "transport")
}

type deadlineTransport struct{ http.Handler }

func (d deadlineTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == "DELETE" {
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	w := httptest.NewRecorder()
	d.ServeHTTP(w, r)
	res := w.Result()
	if res.Header.Get("Content-Type") == "text/event-stream" {
		reader, writer := io.Pipe()
		res.Body = reader
		go func() {
			_, _ = w.Body.WriteTo(writer)
			<-r.Context().Done()
			_ = writer.CloseWithError(r.Context().Err())
		}()
	}
	return res, nil
}

func TestTimeoutWaitingForServerRequestLogsMethodAndReturns504(t *testing.T) {
	s := fakeMCP(t, func(w http.ResponseWriter, r *http.Request, msg rpc) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"jsonrpc":"2.0","id":1,"method":"elicitation/create"}`+"\n\n")
	})
	s.Client().Transport = deadlineTransport{s.Config.Handler}
	synctest.Test(t, func(t *testing.T) {
		w, logs := request(t, authorized(t, s), "call", callBody)
		if w.Code != 504 || w.Body.Len() != 0 || !strings.Contains(logs, `"reason":"timeout"`) || !strings.Contains(logs, `"method":"elicitation/create"`) {
			t.Fatalf("status %d body length %d log %s", w.Code, w.Body.Len(), logs)
		}
	})
}

func TestCallReturnsBeforeSessionCleanup(t *testing.T) {
	s := fakeMCP(t, func(w http.ResponseWriter, r *http.Request, msg rpc) {
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"content":[]}}`, msg.ID)
	})
	s.Client().Transport = deadlineTransport{s.Config.Handler}
	synctest.Test(t, func(t *testing.T) {
		u := authorized(t, s)
		start := time.Now()
		w, _ := request(t, u, "call", callBody)
		if w.Code != 200 || time.Since(start) != 0 {
			t.Fatalf("waited for cleanup: status %d after %s", w.Code, time.Since(start))
		}
	})
}

func TestNullStructuredContentIsOmitted(t *testing.T) {
	s := fakeMCP(t, func(w http.ResponseWriter, r *http.Request, msg rpc) {
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"content":[],"structuredContent":null}}`, msg.ID)
	})
	w, _ := request(t, authorized(t, s), "call", callBody)
	if w.Code != 200 || w.Body.String() != `{"content":[]}` {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
}

func TestUnauthorizedRefreshesWithoutReplayingWriteOrLeakingFailure(t *testing.T) {
	calls := 0
	s := fakeMCP(t, func(w http.ResponseWriter, r *http.Request, msg rpc) {
		if r.URL.Path == "/token" {
			if r.FormValue("client_secret") != "client-secret" || r.FormValue("refresh_token") != "refresh-secret" {
				t.Error("wrong refresh credentials")
			}
			_, _ = io.WriteString(w, `{"access_token":"fresh","expires_in":3600}`)
			return
		}
		calls++
		w.WriteHeader(401)
		_, _ = io.WriteString(w, "private-failure")
	})
	u := authorized(t, s)
	w, logs := request(t, u, "call", callBody)
	if calls != 1 {
		t.Fatalf("upstream calls: %d", calls)
	}
	if checkFailure(t, w, logs, "unauthorized")["upstream_status"] != 401.0 {
		t.Fatalf("missing upstream 401: %s", logs)
	}
	if got, err := u.Access(t.Context(), ""); err != nil || got != "fresh" {
		t.Fatal("next request still unauthorized", err)
	}
}
