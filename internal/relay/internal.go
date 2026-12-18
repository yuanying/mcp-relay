package relay

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strings"
)

var errServiceToken = errors.New("cannot read service account token")

type internalService struct {
	endpoint
	tokenFile string
}

func NewInternal(url, tokenFile string, client *http.Client) Upstream {
	return &internalService{endpoint: endpoint{url: url, client: client}, tokenFile: tokenFile}
}

func (u *internalService) tools(ctx context.Context, c *call, _ *slog.Logger) (toolReply, *upstreamFailure) {
	s := session{endpoint: &u.endpoint, authorize: func(req *http.Request, method string) error {
		data, err := os.ReadFile(u.tokenFile)
		token := strings.TrimSpace(string(data))
		if err != nil || token == "" {
			return errServiceToken
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if method == "tools/call" {
			req.Header.Set("Kutara-Resident", c.Resident)
			req.Header.Set("Kutara-Room", c.Room)
		}
		return nil
	}}
	data, err := s.tools(ctx, c)
	return toolReply{data: data}, err
}
