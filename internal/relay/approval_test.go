package relay

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const eventCall = `{"resident_id":"fern","room_id":"workroom","name":"create_event","arguments":{"summary":"読書会","attendees":[{"email":"lee@example.com"},{"email":"sam@example.com"}],"id":9007199254740993}}`
const prompt = `{"resultType":"input_required","requestState":"private-state","inputRequests":{"approval_choice":{
	"method":"elicitation/create","params":{"mode":"form","message":"**読書会**\n12月27日","requestedSchema":{
		"type":"object","required":["approval_choice"],"properties":{"approval_choice":{"type":"string","title":"private-question?",
		"enum":["ALLOW_ONCE","ALLOW_AUDIENCE_ALWAYS","ALLOW_TOOL_ALWAYS","DENY_ONCE"]}}
	}}
}}}`

func approvalHTTP(t *testing.T, u *OAuth, path, body string, want int) string {
	t.Helper()
	method := "POST"
	if body == "" {
		method = "GET"
	}
	h := Handler{Servers: map[string]Upstream{"test": u}, Log: slog.New(slog.DiscardHandler), Check: func(context.Context, string) int { return 200 }}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, "/v1/servers/test/approvals/"+path, strings.NewReader(body)))
	if w.Code != want {
		t.Fatalf("%s %s: got %d, want %d", method, path, w.Code, want)
	}
	return w.Body.String()
}

func ask(t *testing.T, u *OAuth) string {
	t.Helper()
	w, logs := request(t, u, "call", eventCall)
	var req struct{ ID string }
	if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &req) != nil || req.ID == "" {
		t.Fatalf("want pending approval, got %d %s", w.Code, logs)
	}
	return req.ID
}

func TestApprovalPersistsBefore202AndKeepsContinuationPrivate(t *testing.T) {
	u := statelessOAuth(t, "tools/call", func(statelessParams) string { return prompt })
	w, logs := request(t, u, "call", eventCall)
	var req struct {
		ID, Question, Title, Summary, Effect string
		Requested                            time.Time `json:"requested_at"`
		Expires                              time.Time `json:"expires_at"`
		Source                               struct{ Kind, Name, Asker string }
		Choices                              []string
		Always                               struct{ Scope string }
		Fields                               []struct{ Label, Value string }
	}
	if w.Code != 202 || json.Unmarshal(w.Body.Bytes(), &req) != nil || !regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$`).MatchString(req.ID) {
		t.Fatalf("invalid pending approval: %d %s", w.Code, logs)
	}
	fields, _ := json.Marshal(req.Fields)
	if req.Source.Kind != "house-tool" || req.Source.Name != "Google Calendar" || req.Source.Asker != "Google" || req.Expires.Sub(req.Requested) != 7*24*time.Hour ||
		req.Title != "読書会" || !strings.Contains(req.Summary, "12月27日") || !strings.Contains(req.Effect, "予定を作成") || req.Question != "private-question?" || strings.Join(req.Choices, ",") != "once,always,deny" ||
		req.Always.Scope == "" || !strings.Contains(string(fields), "lee@example.com") || !strings.Contains(string(fields), "sam@example.com") {
		t.Fatal("missing approval details")
	}
	if strings.Contains(w.Body.String(), "private-state") || strings.Contains(logs, "private-") || strings.Contains(logs, "example.com") {
		t.Fatal("continuation or prompt leaked")
	}
	dir := filepath.Dir(u.file)
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		data, err := os.ReadFile(filepath.Join(dir, f.Name()))
		if err != nil || strings.Contains(string(data), "private-") || strings.Contains(string(data), "example.com") {
			t.Fatal("approval not encrypted")
		}
	}
	fresh := openFakeGoogle(t, u.config, dir, u.url)
	if got := approvalHTTP(t, fresh, req.ID, "", 200); got != `{"id":"`+req.ID+`","status":"pending"}` {
		t.Fatalf("after restart: %s", got)
	}
}

func TestApprovalCannotBroadenAudiencePermissionToAlways(t *testing.T) {
	u := statelessOAuth(t, "tools/call", func(statelessParams) string { return strings.Replace(prompt, `"ALLOW_TOOL_ALWAYS",`, "", 1) })
	id := ask(t, u)
	approvalHTTP(t, u, id+"/answer", `{"choice":"always"}`, 400)
}

func TestApprovalRejectsConflictingChoices(t *testing.T) {
	u := statelessOAuth(t, "tools/call", func(statelessParams) string { return prompt })
	id := ask(t, u)
	approvalHTTP(t, u, id+"/answer", `{"choice":"deny","choice":"once"}`, 400)
}

func TestApprovalCannotBeAcknowledgedWhilePending(t *testing.T) {
	u := statelessOAuth(t, "tools/call", func(statelessParams) string { return prompt })
	id := ask(t, u)
	approvalHTTP(t, u, id+"/ack", `{}`, 409)
}

func TestApprovalExpiresAtSevenDaysWithoutCallingGoogle(t *testing.T) {
	u := statelessOAuth(t, "tools/call", func(p statelessParams) string {
		if p.RequestState != "" {
			t.Error("resumed expired approval")
		}
		return prompt
	})
	now := time.Now().UTC()
	u.now = func() time.Time { return now }
	id := ask(t, u)
	now = now.Add(7 * 24 * time.Hour)
	approvalHTTP(t, u, id+"/answer", `{"choice":"once"}`, 409)
	state := approvalHTTP(t, u, id, "", 200)
	if !strings.Contains(state, `"status":"expired"`) || strings.Contains(state, `"choice"`) {
		t.Fatal("expected expiry without an answer")
	}
}

func TestApprovalStatusRequiresAFreshHouseReview(t *testing.T) {
	u := statelessOAuth(t, "tools/call", func(statelessParams) string { return prompt })
	id := ask(t, u)
	h := Handler{Servers: map[string]Upstream{"test": u}, Log: slog.New(slog.DiscardHandler), Check: func(context.Context, string) int { return 503 }}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/v1/servers/test/approvals/"+id, nil))
	if w.Code != 503 || w.Body.Len() != 0 {
		t.Fatal("approval returned without TokenReview")
	}
}

func TestApprovalCannotMoveToAnotherHouseOrLogin(t *testing.T) {
	u := statelessOAuth(t, "tools/call", func(p statelessParams) string {
		if p.RequestState != "" {
			t.Error("resumed under another grant")
		}
		return prompt
	})
	id := ask(t, u)
	other := u.config
	other.House = "other"
	fresh := openFakeGoogle(t, other, filepath.Dir(u.file), u.url)
	approvalHTTP(t, fresh, id, "", 404)
	if err := u.save(credential{ClientID: "registered", Access: "access-secret", Refresh: "other", Expires: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	approvalHTTP(t, u, id+"/answer", `{"choice":"once"}`, 202)
	u.Wait()
	if !strings.Contains(approvalHTTP(t, u, id, "", 200), `"status":"failed"`) {
		t.Fatal("wrong login did not stop approval")
	}
}

func TestApprovalRecoveryResumesAnAcceptedButUnsentCall(t *testing.T) {
	var sent atomic.Int32
	u := statelessOAuth(t, "tools/call", func(p statelessParams) string {
		if p.RequestState == "" {
			return prompt
		}
		sent.Add(1)
		return `{"content":[],"isError":true}`
	})
	id := ask(t, u)
	lock, err := u.lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	approvalHTTP(t, u, id+"/answer", `{"choice":"once"}`, 202)
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(filepath.Dir(u.file))); err != nil {
		t.Fatal(err)
	}
	if err := u.save(credential{Access: "another", Expires: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	u.Wait()
	fresh := openFakeGoogle(t, u.config, dir, u.url)
	fresh.RecoverApprovals()
	fresh.Wait()
	state := approvalHTTP(t, fresh, id, "", 200)
	if sent.Load() != 1 || !strings.Contains(state, `"status":"failed"`) || !strings.Contains(state, `"result":{"content":[],"isError":true}`) {
		t.Fatal("missing recovered tool error")
	}
}

func TestApprovalDoesNotReuseAnswerForAnotherQuestion(t *testing.T) {
	var responses atomic.Int32
	u := statelessOAuth(t, "tools/call", func(p statelessParams) string {
		if p.RequestState != "" && responses.Add(1) > 1 {
			t.Error("reused approval")
			return `{"content":[]}`
		}
		return prompt
	})
	id := ask(t, u)
	approvalHTTP(t, u, id+"/answer", `{"choice":"once"}`, 202)
	u.Wait()
	if !strings.Contains(approvalHTTP(t, u, id, "", 200), `"status":"failed"`) {
		t.Fatal("expected failure on new question")
	}
}

func TestApprovalUnusableResponseDoesNotStrandHouseWithInvalidResult(t *testing.T) {
	u := statelessOAuth(t, "tools/call", func(p statelessParams) string {
		if p.RequestState == "" {
			return prompt
		}
		return `{"content":[{"type":"text"}]}`
	})
	id := ask(t, u)
	approvalHTTP(t, u, id+"/answer", `{"choice":"once"}`, 202)
	u.Wait()
	state := approvalHTTP(t, u, id, "", 200)
	if !strings.Contains(state, `"status":"unknown"`) || strings.Contains(state, `"result":`) {
		t.Fatal("unusable result reported as complete")
	}
}

func TestApprovalOversizeStateDoesNotReportSuccess(t *testing.T) {
	u := statelessOAuth(t, "tools/call", func(p statelessParams) string {
		if p.RequestState == "" {
			return prompt
		}
		return `{"content":[{"type":"text","text":"` + strings.Repeat("a", (8<<20)-100) + `"}]}`
	})
	id := ask(t, u)
	approvalHTTP(t, u, id+"/answer", `{"choice":"once"}`, 202)
	u.Wait()
	state := approvalHTTP(t, u, id, "", 200)
	if !strings.Contains(state, `"status":"unknown"`) || !strings.Contains(state, `"reason":`) || strings.Contains(state, `"result":`) {
		t.Fatal("expected unknown without oversized result")
	}
}

func TestApprovalRejectsMissingDeny(t *testing.T) {
	u := statelessOAuth(t, "tools/call", func(statelessParams) string { return strings.Replace(prompt, `,"DENY_ONCE"`, "", 1) })
	w, logs := request(t, u, "call", eventCall)
	checkFailure(t, w, logs, "input_required")
}

func TestApprovalAcceptsOnlyOneConcurrentAnswer(t *testing.T) {
	u := statelessOAuth(t, "tools/call", func(p statelessParams) string {
		if p.RequestState == "" {
			return prompt
		}
		return `{"content":[]}`
	})
	id := ask(t, u)
	h := Handler{Servers: map[string]Upstream{"test": u}, Log: slog.New(slog.DiscardHandler), Check: func(context.Context, string) int { return 200 }}
	var wg sync.WaitGroup
	codes := make(chan int, 2)
	for range 2 {
		wg.Go(func() {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/servers/test/approvals/"+id+"/answer", strings.NewReader(`{"choice":"once"}`)))
			codes <- w.Code
		})
	}
	wg.Wait()
	if a, b := <-codes, <-codes; min(a, b) != 202 || max(a, b) != 409 {
		t.Fatalf("answers: %d %d", a, b)
	}
}

func TestApprovalResumesOriginalCallOnceAndKeepsResultUntilAck(t *testing.T) {
	var sent atomic.Int32
	u := statelessOAuth(t, "tools/call", func(p statelessParams) string {
		if p.RequestState == "" {
			return prompt
		}
		sent.Add(1)
		answer := p.InputResponses["approval_choice"]
		if p.Name != "create_event" || string(p.Arguments) != `{"summary":"読書会","attendees":[{"email":"lee@example.com"},{"email":"sam@example.com"}],"id":9007199254740993}` ||
			p.RequestState != "private-state" || len(p.InputResponses) != 1 || answer.Action != "accept" || answer.Content["approval_choice"] != "ALLOW_TOOL_ALWAYS" {
			t.Error("changed call or wrong response")
		}
		return `{"resultType":"complete","content":[],"structuredContent":{"event":"created"},"_meta":{"private":true}}`
	})
	id := ask(t, u)
	accepted := approvalHTTP(t, u, id+"/answer", `{"choice":"always"}`, 202)
	u.Wait()
	state := approvalHTTP(t, u, id, "", 200)
	if !strings.Contains(accepted, `"choice":"always"`) || !strings.Contains(accepted, `"answered_at":`) || !strings.Contains(state, `"status":"succeeded"`) ||
		!strings.Contains(state, `"result":{"content":[],"structuredContent":{"event":"created"}}`) || strings.Contains(state, "private") {
		t.Fatal("missing answer or result")
	}
	fresh := openFakeGoogle(t, u.config, filepath.Dir(u.file), u.url)
	if approvalHTTP(t, fresh, id, "", 200) != state || sent.Load() != 1 {
		t.Fatal("lost result or repeated call")
	}
	approvalHTTP(t, fresh, id+"/ack", `{}`, 204)
	approvalHTTP(t, fresh, id, "", 404)
	approvalHTTP(t, fresh, id+"/ack", `{}`, 204)
}

func TestApprovalDenialStaysDeniedEvenIfNotificationFails(t *testing.T) {
	var notified atomic.Bool
	u := statelessOAuth(t, "tools/call", func(p statelessParams) string {
		if p.RequestState == "" {
			return prompt
		}
		answer := p.InputResponses["approval_choice"]
		if answer.Action != "accept" || answer.Content["approval_choice"] != "DENY_ONCE" {
			t.Error("did not decline")
		}
		notified.Store(true)
		return `null`
	})
	id := ask(t, u)
	approvalHTTP(t, u, id+"/answer", `{"choice":"deny"}`, 202)
	u.Wait()
	if !notified.Load() || !strings.Contains(approvalHTTP(t, u, id, "", 200), `"status":"denied"`) {
		t.Fatal("expected denial")
	}
}

func TestApprovalCrashDuringSendBecomesUnknownWithoutRetry(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	u := statelessOAuth(t, "tools/call", func(p statelessParams) string {
		if p.RequestState == "" {
			return prompt
		}
		if p.InputResponses["approval_choice"].Content["approval_choice"] != "ALLOW_ONCE" {
			t.Error("wrong choice")
		}
		started <- struct{}{}
		<-release
		return `{"content":[]}`
	})
	defer close(release)
	id := ask(t, u)
	approvalHTTP(t, u, id+"/answer", `{"choice":"once"}`, 202)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("no continuation")
	}
	if !strings.Contains(approvalHTTP(t, u, id, "", 200), `"status":"running"`) {
		t.Fatal("expected running")
	}
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(filepath.Dir(u.file))); err != nil {
		t.Fatal(err)
	}
	fresh := openFakeGoogle(t, u.config, dir, u.url)
	if !strings.Contains(approvalHTTP(t, fresh, id, "", 200), `"status":"unknown"`) || len(started) > 0 {
		t.Fatal("interrupted write not treated as unknown")
	}
}
