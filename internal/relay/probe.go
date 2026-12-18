package relay

import (
	"context"
	"regexp"
	"slices"
)

const probeVersion = "2026-07-28"

type probeDetails struct {
	keys     []string
	choices  []string
	hasState bool
}

type inputRequest struct {
	Method string
	Params struct {
		Mode            string
		RequestedSchema struct {
			Properties struct {
				ApprovalChoice struct{ Enum []string } `json:"approval_choice"`
			}
		}
	}
}

func (r inputRequest) approvalChoices() []string {
	choices := []string{}
	if r.Method != "elicitation/create" || r.Params.Mode != "form" {
		return choices
	}
	for _, value := range r.Params.RequestedSchema.Properties.ApprovalChoice.Enum {
		switch value {
		case "ALLOW_ONCE", "DENY_ONCE", "ALLOW_TOOL_ALWAYS", "ALLOW_RESOURCE_ALWAYS", "ALLOW_AUDIENCE_ALWAYS", "ALLOW_OWNER_ALWAYS":
			if !slices.Contains(choices, value) {
				choices = append(choices, value)
			}
		}
	}
	return choices
}

var inputKey = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

func (s *session) probeCall(ctx context.Context, params *toolParams) ([]byte, *upstreamFailure) {
	s.version = probeVersion
	request := struct {
		*toolParams
		Meta map[string]any `json:"_meta"`
	}{params, map[string]any{
		"io.modelcontextprotocol/protocolVersion":    probeVersion,
		"io.modelcontextprotocol/clientInfo":         map[string]string{"name": "mcp-relay", "version": "1"},
		"io.modelcontextprotocol/clientCapabilities": map[string]any{"elicitation": map[string]any{"form": struct{}{}}},
	}}
	var result struct {
		toolResult
		ResultType    string
		InputRequests map[string]inputRequest
		RequestState  string
	}
	if err := s.send(ctx, "tools/call", request, &result); err != nil {
		return nil, err
	}
	switch result.ResultType {
	case "", "complete":
		return result.marshal()
	case string(inputRequired):
		details := &probeDetails{
			keys:     []string{},
			choices:  result.InputRequests["approval_choice"].approvalChoices(),
			hasState: result.RequestState != "",
		}
		for key := range result.InputRequests {
			if len(details.keys) < 16 && inputKey.MatchString(key) {
				details.keys = append(details.keys, key)
			}
		}
		slices.Sort(details.keys)
		return nil, &upstreamFailure{reason: inputRequired, probe: details}
	default:
		return nil, &upstreamFailure{reason: invalidResponse}
	}
}
