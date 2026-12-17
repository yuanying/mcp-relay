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
			h := Handler{Servers: map[string]*Upstream{"test": u}, Check: func(context.Context, string) int { return tc.auth }, Log: slog.New(slog.DiscardHandler)}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/servers/"+tc.path, strings.NewReader(tc.body)))
			if w.Code != tc.want {
				t.Fatalf("got %d, want %d", w.Code, tc.want)
			}
		})
	}
}

func authorized(t *testing.T, s *httptest.Server) *Upstream {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/client", []byte(`{"client_id":"registered","client_secret":"client-secret"}`), 0600); err != nil {
		t.Fatal(err)
	}
	u, err := Open(Server{ID: "test", URL: s.URL + "/mcp", TokenURL: s.URL + "/token", ClientFile: dir + "/client"}, dir, make([]byte, 32), s.Client())
	if err != nil {
		t.Fatal(err)
	}
	if err := u.save(credential{"registered", "access-secret", "refresh-secret", time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	return u
}

func request(t *testing.T, u *Upstream, op, body string) (*httptest.ResponseRecorder, string) {
	t.Helper()
	var logs bytes.Buffer
	h := Handler{Servers: map[string]*Upstream{"test": u}, Check: func(ctx context.Context, header string) int {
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
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	defer s.Close()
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
	defer s.Close()
	w, _ := request(t, authorized(t, s), "list", "{}")
	if w.Code != 502 || w.Body.Len() != 0 {
		t.Fatalf("returned %d with %d bytes", w.Code, w.Body.Len())
	}
}

func TestCallForwardsOnlyToolParamsAndAuditsOnlyIdentity(t *testing.T) {
	const result = `{"content":[{"type":"text","text":"private-result"}],"structuredContent":{"ok":false},"isError":true}`
	s := fakeMCP(t, func(w http.ResponseWriter, r *http.Request, msg rpc) {
		if msg.Method != "tools/call" || string(msg.Params) != `{"name":"create","arguments":{"note":"private-note"}}` {
			t.Errorf("wrong tool params %s", msg.Params)
		}
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":%s}`, msg.ID, result)
	})
	defer s.Close()
	w, logs := request(t, authorized(t, s), "call", callBody)
	if w.Code != 200 || w.Body.String() != result {
		t.Fatalf("lost tool error: %d %s", w.Code, w.Body)
	}
	if !strings.Contains(logs, "fern") || !strings.Contains(logs, "office") || strings.Contains(logs, "private-") || strings.Contains(logs, "secret") {
		t.Fatalf("bad audit: %s", logs)
	}
}

type slowDelete struct{ http.Handler }

func (d slowDelete) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == "DELETE" {
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	w := httptest.NewRecorder()
	d.ServeHTTP(w, r)
	return w.Result(), nil
}

func TestCallReturnsBeforeSessionCleanup(t *testing.T) {
	s := fakeMCP(t, func(w http.ResponseWriter, r *http.Request, msg rpc) {
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"content":[]}}`, msg.ID)
	})
	defer s.Close()
	s.Client().Transport = slowDelete{s.Config.Handler}
	synctest.Test(t, func(t *testing.T) {
		u := authorized(t, s)
		defer u.Wait()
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
	defer s.Close()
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
	defer s.Close()
	u := authorized(t, s)
	w, logs := request(t, u, "call", callBody)
	if calls != 1 || w.Code != 502 || w.Body.Len() != 0 || strings.Contains(logs, "private-") || strings.Contains(logs, "secret") {
		t.Fatalf("calls %d status %d logs %s", calls, w.Code, logs)
	}
	if got, err := u.Access(t.Context(), ""); err != nil || got != "fresh" {
		t.Fatal("next request still unauthorized", err)
	}
}
