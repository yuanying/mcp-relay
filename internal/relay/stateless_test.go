package relay

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
)

type statelessParams struct {
	Name           string
	Arguments      json.RawMessage
	Cursor         string
	RequestState   string
	InputResponses map[string]struct {
		Action  string
		Content map[string]string
	}
	Meta struct {
		Version      string                         `json:"io.modelcontextprotocol/protocolVersion"`
		Client       struct{ Name, Version string } `json:"io.modelcontextprotocol/clientInfo"`
		Capabilities map[string]any                 `json:"io.modelcontextprotocol/clientCapabilities"`
	} `json:"_meta"`
}

func statelessOAuth(t *testing.T, method string, result func(statelessParams) string) *OAuth {
	t.Helper()
	return statelessResponse(t, method, func(w http.ResponseWriter, id int, p statelessParams) {
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":%s}`, id, result(p))
	})
}

func statelessResponse(t *testing.T, method string, write func(http.ResponseWriter, int, statelessParams)) *OAuth {
	t.Helper()
	unsafeHeader := regexp.MustCompile(`[^\x20-\x7e\t]`)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg struct {
			ID     int
			Method string
			Params statelessParams
		}
		if r.Method != "POST" || r.Header.Get("Mcp-Session-Id") != "" || json.NewDecoder(r.Body).Decode(&msg) != nil || msg.Method != method {
			t.Errorf("want only stateless %s, got %s %s", method, r.Method, msg.Method)
			w.WriteHeader(400)
			return
		}
		if r.Header.Get("Authorization") != "Bearer access-secret" || r.Header.Get("Content-Type") != "application/json" ||
			r.Header.Get("Accept") != "application/json, text/event-stream" {
			t.Error("missing OAuth credential or media type")
		}
		meta := msg.Params.Meta
		if meta.Version != "2026-07-28" || meta.Client.Name != "mcp-relay" || meta.Client.Version == "" ||
			!reflect.DeepEqual(meta.Capabilities, map[string]any{"elicitation": map[string]any{"form": map[string]any{}}}) {
			t.Error("want stateless metadata with form elicitation")
		}
		w.Header().Set("Content-Type", "application/json")
		name := r.Header.Get("Mcp-Name")
		invalidName := unsafeHeader.MatchString(name)
		if strings.HasPrefix(name, "=?base64?") && strings.HasSuffix(name, "?=") {
			decoded, err := base64.StdEncoding.DecodeString(strings.TrimSuffix(strings.TrimPrefix(name, "=?base64?"), "?="))
			if err != nil {
				invalidName = true
			}
			name = string(decoded)
		}
		if invalidName || meta.Version == "" || r.Header.Get("MCP-Protocol-Version") != meta.Version || r.Header.Get("Mcp-Method") != msg.Method ||
			(method == "tools/call" && (name == "" || name != msg.Params.Name)) || (method == "tools/list" && r.Header.Values("Mcp-Name") != nil) {
			w.WriteHeader(400)
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"error":{"code":-32020,"message":"HeaderMismatch"}}`, msg.ID)
			return
		}
		write(w, msg.ID, msg.Params)
	}))
	t.Cleanup(s.Close)
	cfg := OAuthConfig{ID: "test", URL: "https://calendarmcp.googleapis.com/mcp/v1"}
	dir := t.TempDir()
	u := openFakeGoogle(t, cfg, dir, s.URL)
	if err := u.save(credential{ClientID: "registered", Access: "access-secret", Refresh: "refresh-secret", Expires: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"protocol":"2026-07-28"}`), &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.House = "system:serviceaccount:home:house"
	return openFakeGoogle(t, cfg, dir, s.URL)
}

func openFakeGoogle(t *testing.T, cfg OAuthConfig, dir, target string) *OAuth {
	t.Helper()
	u, err := Open(cfg, dir, make([]byte, 32), &http.Client{CheckRedirect: NoRedirect})
	if err != nil {
		t.Fatal(err)
	}
	u.url = target
	t.Cleanup(u.Wait)
	return u
}

func TestStatelessCallPassesHeaderValidationWithoutInitialize(t *testing.T) {
	u := statelessOAuth(t, "tools/call", func(params statelessParams) string {
		if params.Name != "create" || string(params.Arguments) != `{"note":"private-note"}` {
			t.Error("changed tool or arguments")
		}
		return `{"resultType":"complete","content":[],"structuredContent":{"ok":true}}`
	})
	w, logs := request(t, u, "call", callBody)
	if w.Code != 200 || w.Body.String() != `{"content":[],"structuredContent":{"ok":true}}` {
		t.Fatalf("call %d %s", w.Code, logs)
	}
}

func TestStatelessCallPreservesNamesThatNeedBase64(t *testing.T) {
	for _, name := range []string{"予定", " padded ", "line\nbreak", "=?base64?Zm9v?="} {
		u := statelessOAuth(t, "tools/call", func(params statelessParams) string {
			if params.Name != name {
				t.Error("changed name in body")
			}
			return `{"content":[]}`
		})
		w, logs := request(t, u, "call", strings.Replace(callBody, `"create"`, fmt.Sprintf("%q", name), 1))
		if w.Code != 200 {
			t.Fatalf("call %q: %d %s", name, w.Code, logs)
		}
	}
}

func TestStatelessListPassesHeaderValidationOnEveryPage(t *testing.T) {
	u := statelessOAuth(t, "tools/list", func(params statelessParams) string {
		switch params.Cursor {
		case "":
			return `{"resultType":"complete","tools":[{"name":"a"}],"nextCursor":"next"}`
		case "next":
			return `{"tools":[{"name":"b"}]}`
		default:
			t.Error("wrong cursor")
			return `{}`
		}
	})
	w, logs := request(t, u, "list", "{}")
	if w.Code != 200 || w.Body.String() != `{"tools":[{"name":"a"},{"name":"b"}]}` {
		t.Fatalf("list %d %s", w.Code, logs)
	}
}

func TestUnsupportedInputRequiredReturns502WithoutLoggingThePrompt(t *testing.T) {
	u := statelessOAuth(t, "tools/call", func(statelessParams) string {
		return `{"resultType":"input_required","requestState":"private-state","inputRequests":{"private-key":{"method":"elicitation/create","params":{"message":"private-prompt"}}}}`
	})
	w, logs := request(t, u, "call", callBody)
	checkFailure(t, w, logs, "input_required")
}

func TestStatelessListLogsOnlyNamesOfToolsWithHeaderAnnotations(t *testing.T) {
	u := statelessOAuth(t, "tools/list", func(statelessParams) string {
		return `{"tools":[
			{"name":"ordinary","description":"x-mcp-header","inputSchema":{"type":"object","properties":{"other":true}}},
			{"name":"regional","inputSchema":{"type":"object","properties":{"private-arg":{"type":"string","x-mcp-header":"private-header"}}}}
		]}`
	})
	w, logs := request(t, u, "list", "{}")
	if !strings.Contains(w.Body.String(), `"regional"`) {
		t.Fatal("missing annotated tool in list response")
	}
	if w.Code != 200 || !strings.Contains(logs, `"regional"`) || strings.Contains(logs, "ordinary") || strings.Contains(logs, "private-") {
		t.Fatalf("list %d %s", w.Code, logs)
	}
}
