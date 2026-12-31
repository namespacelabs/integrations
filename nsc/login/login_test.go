package login_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"namespacelabs.dev/integrations/nsc/login"
)

func TestLogin(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		body      string
		wantError string
	}{
		{"approved", 200, `{"tenant_token":"approved"}`, ""},
		{"expired", 504, `{"code":"deadline_exceeded","message":"expired login"}`, "expired login"},
		{"missing token", 200, `{}`, "missing login token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mux := http.NewServeMux()
			mux.HandleFunc("POST /nsl.signin.SigninService/StartLogin", func(w http.ResponseWriter, r *http.Request) {
				var req map[string]any
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
				assert.Equal(t, "tenant_first", req["tenant_id"])
				assert.NotContains(t, req, "session_duration_secs")
				io.WriteString(w, `{"login_id":"original","login_url":"https://example.org/approve","kind":"tenant","poll_interval_seconds":1,"expires_in_seconds":10}`)
			})
			var polls atomic.Int32
			mux.HandleFunc("POST /nsl.signin.SigninService/CompleteLogin", func(w http.ResponseWriter, r *http.Request) {
				var req map[string]any
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
				assert.Equal(t, "original", req["login_id"])
				assert.Equal(t, "POLL", req["mode"])
				switch polls.Add(1) {
				case 1:
					w.WriteHeader(524)
					return
				case 2:
					w.WriteHeader(http.StatusGatewayTimeout)
					return
				case 3:
					io.WriteString(w, `{"pending":true}`)
					return
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			})
			srv := httptest.NewServer(mux)
			defer srv.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			flow, err := login.Client{Endpoint: srv.URL}.Start(ctx, "tenant_first", 0)
			if !assert.NoError(t, err) {
				return
			}
			start := time.Now()
			result, err := flow.Wait(ctx)
			assert.GreaterOrEqual(t, time.Since(start), 4*time.Second)
			assert.Equal(t, int32(4), polls.Load())
			if tc.wantError != "" {
				assert.ErrorContains(t, err, tc.wantError)
				assert.Nil(t, result)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, &login.Result{TenantToken: "approved"}, result)
			}
		})
	}
}
