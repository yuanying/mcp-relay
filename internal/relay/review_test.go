package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func TestOnlyHouseTokenForRelayPassesReview(t *testing.T) {
	const house = "system:serviceaccount:home:house"
	for _, tc := range []struct {
		name string
		code int
		body string
		want int
	}{
		{"house", 201, `{"status":{"authenticated":true,"audiences":["relay"],"user":{"username":"system:serviceaccount:home:house"}}}`, 200},
		{"resident", 201, `{"status":{"authenticated":true,"audiences":["relay"],"user":{"username":"system:serviceaccount:home:resident"}}}`, 403},
		{"api audience", 201, `{"status":{"authenticated":true,"audiences":["api"],"user":{"username":"system:serviceaccount:home:house"}}}`, 401},
		{"unauthenticated", 201, `{"status":{"user":{}}}`, 401},
		{"invalid bearer", 201, `{"status":{"user":{},"error":"invalid bearer token"}}`, 401},
		{"contradictory review", 201, `{"status":{"authenticated":true,"error":"unavailable"}}`, 503},
		{"missing status", 201, `{}`, 503},
		{"API unavailable", 500, `{"status":{"user":{}}}`, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var review struct {
					Spec struct {
						Token     string
						Audiences []string
					}
				}
				if r.URL.Path != "/apis/authentication.k8s.io/v1/tokenreviews" || r.Method != "POST" || r.Header.Get("Authorization") != "Bearer reviewer" ||
					json.NewDecoder(r.Body).Decode(&review) != nil || review.Spec.Token != "house-token" || len(review.Spec.Audiences) != 1 || review.Spec.Audiences[0] != "relay" {
					t.Error("wrong review request")
				}
				w.WriteHeader(tc.code)
				_, _ = fmt.Fprint(w, tc.body)
			}))
			defer api.Close()
			file := t.TempDir() + "/token"
			if err := os.WriteFile(file, []byte("reviewer"), 0600); err != nil {
				t.Fatal(err)
			}
			review := Reviewer{api.Client(), api.URL, file, "relay", house}
			if got := review.Check(context.Background(), "Bearer house-token"); got != tc.want {
				t.Fatalf("got %d, want %d", got, tc.want)
			}
		})
	}
}
