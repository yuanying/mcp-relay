package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

const (
	timeout     = 25 * time.Second
	maxRequest  = 64 << 10
	maxResponse = 8 << 20
)

type toolReply struct {
	data    []byte
	pending bool
}

type Upstream interface {
	tools(context.Context, *call, *slog.Logger) (toolReply, *upstreamFailure)
	Wait()
}

type Handler struct {
	Servers map[string]Upstream
	Check   func(context.Context, string) int
	Log     *slog.Logger
}

type toolParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type call struct {
	Resident string `json:"resident_id"`
	Room     string `json:"room_id"`
	toolParams
}

func (h Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	_ = http.NewResponseController(w).SetReadDeadline(deadline)
	status := h.Check(ctx, r.Header.Get("Authorization"))
	log := h.Log
	var data []byte
	if status == http.StatusOK {
		data, status, log = h.handle(ctx, r, log)
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || !time.Now().Before(deadline) {
		status = http.StatusGatewayTimeout
	}
	log.Info("relay", "status", status)
	if status != http.StatusOK && status != http.StatusAccepted {
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func (h Handler) handle(ctx context.Context, r *http.Request, log *slog.Logger) ([]byte, int, *slog.Logger) {
	path, ok := strings.CutPrefix(r.URL.EscapedPath(), "/v1/servers/")
	id, path, _ := strings.Cut(path, "/")
	u := h.Servers[id]
	if !ok || u == nil {
		return nil, 404, log
	}
	if tail, found := strings.CutPrefix(path, "approvals/"); found {
		oauth, ok := u.(*OAuth)
		if !ok || oauth.config.Protocol != StatelessProtocol {
			return nil, 404, log
		}
		data, status := oauth.approvalHTTP(r.WithContext(ctx), tail, log)
		return data, status, log.With("server", id, "operation", "approval")
	}
	op, found := strings.CutPrefix(path, "tools/")
	if !found || (op != "list" && op != "call") {
		return nil, 404, log
	}
	if r.Method != "POST" {
		return nil, 405, log
	}
	log = log.With("server", id, "operation", op)
	body, err := readBounded(r.Body, maxRequest)
	if errors.Is(err, errTooLarge) {
		return nil, 413, log
	}
	if err != nil || !json.Valid(body) {
		return nil, 400, log
	}
	body = bytes.TrimSpace(body)
	if body[0] != '{' {
		return nil, 400, log
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	var params *call
	if op == "call" {
		var c call
		if decoder.Decode(&c) != nil || c.Resident == "" || c.Room == "" || c.Name == "" || len(c.Arguments) == 0 || c.Arguments[0] != '{' {
			return nil, 400, log
		}
		log = log.With("resident_id", c.Resident, "room_id", c.Room, "tool", c.Name)
		params = &c
	} else if decoder.Decode(&struct{}{}) != nil {
		return nil, 400, log
	}
	result, failure := u.tools(ctx, params, log)
	if len(result.data) > maxResponse {
		failure = &upstreamFailure{reason: tooLarge}
	}
	if failure != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			failure.reason = timeoutFailure
		}
		return nil, 502, failure.withLog(log)
	}
	if result.pending {
		return result.data, 202, log
	}
	return result.data, 200, log
}

func (f *upstreamFailure) withLog(log *slog.Logger) *slog.Logger {
	log = log.With("reason", f.reason)
	if f.status != 0 {
		log = log.With("upstream_status", f.status)
	}
	if f.mediaType != "" {
		log = log.With("media_type", f.mediaType)
	}
	if f.rpcCode != nil {
		log = log.With("rpc_code", *f.rpcCode)
	}
	if f.method != "" {
		log = log.With("method", f.method)
	}
	return log
}
