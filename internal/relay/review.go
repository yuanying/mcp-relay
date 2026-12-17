package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"strings"
)

type Reviewer struct {
	Client                          *http.Client
	API, TokenFile, Audience, House string
}

func (v Reviewer) Check(ctx context.Context, authorization string) int {
	scheme, token, ok := strings.Cut(authorization, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" || strings.ContainsAny(token, " \t") {
		return http.StatusUnauthorized
	}
	credential, err := os.ReadFile(v.TokenFile)
	if err != nil {
		return http.StatusServiceUnavailable
	}
	payload, err := json.Marshal(map[string]any{
		"apiVersion": "authentication.k8s.io/v1", "kind": "TokenReview",
		"spec": map[string]any{"token": token, "audiences": []string{v.Audience}},
	})
	if err != nil {
		return http.StatusServiceUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, v.API+"/apis/authentication.k8s.io/v1/tokenreviews", bytes.NewReader(payload))
	if err != nil {
		return http.StatusServiceUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(credential)))
	var reply struct {
		Status *struct {
			Authenticated *bool
			Audiences     []string
			Error         string
			User          struct{ Username string }
		}
	}
	if err := exchange(v.Client, req, &reply); err != nil || reply.Status == nil || reply.Status.Authenticated == nil {
		return http.StatusServiceUnavailable
	}
	status := reply.Status
	if !*status.Authenticated {
		return http.StatusUnauthorized
	}
	if status.Error != "" {
		return http.StatusServiceUnavailable
	}
	if !slices.Contains(status.Audiences, v.Audience) {
		return http.StatusUnauthorized
	}
	if status.User.Username != v.House {
		return http.StatusForbidden
	}
	return http.StatusOK
}
