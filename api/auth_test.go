package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

type stubBearerSource string

func (s stubBearerSource) IssueToken(context.Context, time.Duration, bool) (string, error) {
	return string(s), nil
}

type stubDPoPSource struct {
	grant       string
	lastBinding RequestAuthBinding
	lastMinDur  time.Duration
	lastForce   bool
}

func (s *stubDPoPSource) IssueToken(context.Context, time.Duration, bool) (string, error) {
	return s.grant, nil
}

func (s *stubDPoPSource) AuthenticateRequest(_ context.Context, minDuration time.Duration, force bool, binding RequestAuthBinding) (RequestAuthHeaders, error) {
	s.lastBinding = binding
	s.lastMinDur = minDuration
	s.lastForce = force
	return RequestAuthHeaders{
		Authorization: "DPoP " + s.grant,
		DPoP:          "proof:" + binding.Method + ":" + binding.Target,
	}, nil
}

func TestCanonicalHTTPTarget(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"HTTPS://api.example.com/v1/foo?b=2&a=1#frag", "https://api.example.com/v1/foo?b=2&a=1"},
		{"https://user:pass@api.example.com/v1/a%20b", "https://api.example.com/v1/a%20b"},
		{"wss://gate.example.com/inst/hsvc.unixsocket?name=sock", "https://gate.example.com/inst/hsvc.unixsocket?name=sock"},
		{"ws://127.0.0.1:8080/ws", "http://127.0.0.1:8080/ws"},
	}
	for _, tc := range cases {
		u, err := url.Parse(tc.raw)
		assert.NoError(t, err)
		assert.Equal(t, tc.want, CanonicalHTTPTarget(u))
	}
}

func TestSetHTTPRequestAuthAndRoundTripper(t *testing.T) {
	t.Run("bearer fallback", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "https://api.example.com/svc/Method?x=1#ignored", nil)
		req.Header.Set("DPoP", "stale")
		assert.NoError(t, SetHTTPRequestAuth(context.Background(), req, stubBearerSource("nsct_abc"), 5*time.Minute, false))
		assert.Equal(t, "Bearer nsct_abc", req.Header.Get("Authorization"))
		assert.Empty(t, req.Header.Get("DPoP"))
	})

	t.Run("dpop authenticator via http client", func(t *testing.T) {
		var gotAuth, gotDPoP string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuth = r.Header.Get("Authorization")
			gotDPoP = r.Header.Get("DPoP")
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		src := &stubDPoPSource{grant: "nscy_grant"}
		client := NewHTTPClient(src, 3*time.Minute, srv.Client())
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/nsl.test/Call?k=v#frag", nil)
		assert.NoError(t, err)

		resp, err := client.Do(req)
		assert.NoError(t, err)
		if resp != nil {
			_ = resp.Body.Close()
		}
		assert.Empty(t, req.Header.Get("Authorization"), "RoundTrip must not mutate caller request")
		assert.Equal(t, "DPoP nscy_grant", gotAuth)
		assert.Equal(t, "proof:POST:"+srv.URL+"/nsl.test/Call?k=v", gotDPoP)
		assert.Equal(t, 3*time.Minute, src.lastMinDur)
		assert.False(t, src.lastForce)
	})

	t.Run("SetHTTPHeaderAuth normalizes wss endpoint", func(t *testing.T) {
		hdrs := http.Header{}
		src := &stubDPoPSource{grant: "nscy_ws"}
		err := SetHTTPHeaderAuth(context.Background(), hdrs, http.MethodGet, "wss://gate.example.com/inst/hsvc.sock?name=a#frag", src, 5*time.Minute, false)
		assert.NoError(t, err)
		assert.Equal(t, "DPoP nscy_ws", hdrs.Get("Authorization"))
		assert.Equal(t, "proof:GET:https://gate.example.com/inst/hsvc.sock?name=a", hdrs.Get("DPoP"))
	})
}
