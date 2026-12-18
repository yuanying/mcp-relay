package relay

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"log/slog"
	"time"
)

const unknownReason = "結果を確認できませんでした。書き込みが済んでいる可能性があります。"

func (s *approvalState) finish(now time.Time, status, reason string) {
	s.Finished = now
	s.Status = status
	s.Reason = reason
}

func (u *OAuth) logResume(log *slog.Logger, a approval, failure *upstreamFailure) {
	if failure != nil {
		log = failure.withLog(log)
	}
	log.Info("relay", "server", u.config.ID, "operation", "resume", "tool", a.Call.Name, "status", a.State.Status)
}

func (u *OAuth) schedule(a approval, log *slog.Logger) {
	id := a.State.ID
	u.active[id] = true
	u.background.Go(func() {
		var failure *upstreamFailure
		defer func() {
			u.logResume(log, a, failure)
			u.approvals.Lock()
			delete(u.active, id)
			u.approvals.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		access, err := u.access(ctx, "")
		if err != nil || access.loginID == "" || access.loginID != a.LoginID {
			failure = &upstreamFailure{reason: failureFrom(err, accessFailure)}
			if a.State.Status != "denied" {
				a.State.finish(u.now().UTC(), "failed", "元の認可を確認できないため実行しませんでした。")
				_ = u.saveApproval(approval{State: a.State})
			}
			return
		}
		params := rpcParams{toolParams: &a.Call, RequestState: a.RequestState, InputResponses: map[string]any{
			"approval_choice": map[string]any{"action": "accept", "content": map[string]string{"approval_choice": googleChoice[a.State.Choice]}},
		}}
		s := u.session(access.token, log)
		if a.State.Status == "denied" {
			failure = s.send(ctx, "tools/call", params, &toolResult{})
			return
		}
		a.Started = true
		if u.saveApproval(a) != nil {
			failure = &upstreamFailure{reason: "storage"}
			return
		}
		var result toolResult
		failure = s.send(ctx, "tools/call", params, &result)
		failure = a.State.complete(u.now().UTC(), result, failure)
		_ = u.saveApproval(approval{State: a.State})
	})
}

func (f *upstreamFailure) rejectedBeforeCall() bool {
	if f.rpcCode == nil {
		return false
	}
	switch *f.rpcCode {
	case -32020, -32021, -32022, -32600, -32601, -32602, -32700:
		return true
	}
	return false
}

func houseContent(raw json.RawMessage) bool {
	var blocks []struct {
		Type     string  `json:"type"`
		Text     *string `json:"text"`
		Data     *string `json:"data"`
		MIME     *string `json:"mimeType"`
		URI      *string `json:"uri"`
		Name     *string `json:"name"`
		Resource *struct {
			URI  *string `json:"uri"`
			Text *string `json:"text"`
			Blob *string `json:"blob"`
		} `json:"resource"`
	}
	if jsonv2.Unmarshal(raw, &blocks) != nil || blocks == nil {
		return false
	}
	for _, b := range blocks {
		switch b.Type {
		case "text":
			if b.Text == nil {
				return false
			}
		case "image", "audio":
			if b.Data == nil || b.MIME == nil {
				return false
			}
		case "resource_link":
			if b.URI == nil || b.Name == nil {
				return false
			}
		case "resource":
			if b.Resource == nil || b.Resource.URI == nil || b.Resource.Text == nil && b.Resource.Blob == nil {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func (s *approvalState) complete(now time.Time, result toolResult, failure *upstreamFailure) *upstreamFailure {
	if failure == nil && !houseContent(result.Content) {
		failure = &upstreamFailure{reason: invalidResponse}
	}
	if failure == nil {
		s.Result, failure = result.marshal()
	}
	if failure != nil {
		switch {
		case failure.reason == inputRequired:
			s.finish(now, "failed", "Google が新たな承認を求めたため実行しませんでした。")
		case failure.reason == unauthorized || failure.status == 400 || failure.rejectedBeforeCall():
			s.finish(now, "failed", "Google が要求を受け付けませんでした。")
		default:
			s.finish(now, "unknown", unknownReason)
		}
		return failure
	}
	if result.IsError != nil && *result.IsError {
		s.finish(now, "failed", "道具が失敗を返しました。")
	} else {
		s.finish(now, "succeeded", "")
	}
	if data, err := json.Marshal(s); err != nil || len(data) > maxResponse {
		s.Result = nil
		s.finish(now, "unknown", "結果が大きすぎて保存できませんでした。書き込みが済んでいる可能性があります。")
		return &upstreamFailure{reason: tooLarge}
	}
	return nil
}
