package relay

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

type approval struct {
	Request      *approvalRequest `json:",omitempty"`
	Call         toolParams       `json:",omitzero"`
	RequestState string           `json:",omitempty"`
	LoginID      string           `json:",omitempty"`
	Started      bool             `json:",omitempty"`
	Acked        time.Time        `json:"acked_at,omitzero"`
	State        approvalState
}

type approvalAnswer struct {
	Choice   string    `json:"choice,omitempty"`
	Answered time.Time `json:"answered_at,omitzero"`
}

type approvalState struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	approvalAnswer
	Finished time.Time       `json:"finished_at,omitzero"`
	Result   json.RawMessage `json:"result,omitempty"`
	Reason   string          `json:"reason,omitempty"`
}

var uuid = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func (u *OAuth) approvalBinding(id string) []byte {
	return []byte("approval\x00" + u.config.House + "\x00" + id + "\x00" + string(u.binding))
}

func (u *OAuth) saveApproval(a approval) error {
	id := a.State.ID
	return u.writeEncrypted(u.file+".approval-"+id, u.approvalBinding(id), a)
}

func (u *OAuth) loadApproval(id string) (approval, error) {
	var a approval
	data, err := os.ReadFile(u.file + ".approval-" + id)
	if err != nil {
		return a, err
	}
	plain, err := u.aead.Open(nil, nil, data, u.approvalBinding(id))
	if err != nil {
		return a, os.ErrNotExist
	}
	err = json.Unmarshal(plain, &a)
	return a, err
}

func (u *OAuth) RecoverApprovals(log *slog.Logger) {
	if u.config.Protocol != StatelessProtocol {
		return
	}
	entries, err := os.ReadDir(filepath.Dir(u.file))
	if err != nil {
		return
	}
	for _, entry := range entries {
		id, ok := strings.CutPrefix(entry.Name(), filepath.Base(u.file)+".approval-")
		if ok && uuid.MatchString(id) {
			u.approvals.Lock()
			if a, err := u.loadApproval(id); err == nil {
				_ = u.reconcile(&a, u.now().UTC(), log)
			}
			u.approvals.Unlock()
		}
	}
}

func (u *OAuth) reconcile(a *approval, now time.Time, log *slog.Logger) error {
	id := a.State.ID
	switch {
	case a.State.Status == "pending" && !now.Before(a.Request.Expires):
		*a = approval{State: approvalState{ID: id, Status: "expired", Finished: a.Request.Expires}}
		return u.saveApproval(*a)
	case a.State.Status == "running" && !u.active[id]:
		if a.Started {
			a.State.finish(now, "unknown", unknownReason)
			if err := u.saveApproval(approval{State: a.State}); err != nil {
				return err
			}
			u.logResume(log, *a, nil)
			return nil
		}
		u.schedule(*a, log)
	}
	return nil
}

func (u *OAuth) approvalHTTP(r *http.Request, path string, log *slog.Logger) ([]byte, int) {
	id, op, post := strings.Cut(path, "/")
	if !uuid.MatchString(id) || post && op != "answer" && op != "ack" {
		return nil, 404
	}
	if post && r.Method != "POST" || !post && r.Method != "GET" {
		return nil, 405
	}
	body, err := readBounded(r.Body, maxRequest)
	if errors.Is(err, errTooLarge) {
		return nil, 413
	}
	var answer struct {
		Choice string `json:"choice"`
	}
	if err != nil {
		return nil, 400
	}
	switch op {
	case "answer":
		if jsonv2.Unmarshal(body, &answer, jsonv2.RejectUnknownMembers(true)) != nil || answer.Choice == "" {
			return nil, 400
		}
	case "ack":
		var ack *struct{}
		if jsonv2.Unmarshal(body, &ack, jsonv2.RejectUnknownMembers(true)) != nil || ack == nil {
			return nil, 400
		}
	default:
		if len(body) != 0 {
			return nil, 400
		}
	}
	u.approvals.Lock()
	defer u.approvals.Unlock()
	if r.Context().Err() != nil {
		return nil, 504
	}
	a, err := u.loadApproval(id)
	if errors.Is(err, os.ErrNotExist) {
		return nil, 404
	}
	now := u.now().UTC()
	if err != nil || u.reconcile(&a, now, log) != nil {
		return nil, 503
	}
	switch op {
	case "ack":
		if a.State.Status == "acked" {
			return nil, 204
		}
		if a.State.Finished.IsZero() {
			return nil, 409
		}
		if u.saveApproval(approval{State: approvalState{ID: id, Status: "acked"}, Acked: now}) != nil {
			return nil, 503
		}
		return nil, 204
	case "answer":
		if a.State.Status != "pending" {
			return nil, 409
		}
		if !slices.Contains(a.Request.Choices, answer.Choice) {
			return nil, 400
		}
		a.State.approvalAnswer = approvalAnswer{Choice: answer.Choice, Answered: now}
		a.State.Status = "running"
		record := a
		if answer.Choice == "deny" {
			a.State.finish(now, "denied", "")
			record = approval{State: a.State}
		}
		if u.saveApproval(record) != nil {
			return nil, 503
		}
		u.schedule(a, log)
		data, _ := json.Marshal(a.State.approvalAnswer)
		return data, 202
	default:
		if a.State.Status == "acked" {
			return nil, 404
		}
		data, err := json.Marshal(a.State)
		if err != nil || len(data) > maxResponse {
			return nil, 502
		}
		return data, 200
	}
}
