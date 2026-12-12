package api

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// AuthenticateRequest returns the authentication headers for a single request.
// When src implements RequestAuthenticator it delegates proof-of-possession signing
// to src; otherwise it issues a Bearer token via src.IssueToken.
func AuthenticateRequest(ctx context.Context, src TokenSource, minDuration time.Duration, force bool, binding RequestAuthBinding) (RequestAuthHeaders, error) {
	if src == nil {
		return RequestAuthHeaders{}, fmt.Errorf("token source is required")
	}
	if auth, ok := src.(RequestAuthenticator); ok {
		return auth.AuthenticateRequest(ctx, minDuration, force, binding)
	}
	tok, err := src.IssueToken(ctx, minDuration, force)
	if err != nil {
		return RequestAuthHeaders{}, err
	}
	return RequestAuthHeaders{
		Authorization: "Bearer " + tok,
	}, nil
}

// CanonicalHTTPTarget formats u into the canonical HTTP target URI expected by
// Namespace DPoP verification (<scheme>://<host><escaped-path>[?<raw-query>],
// stripping userinfo and fragment, normalizing WebSocket schemes to HTTP).
func CanonicalHTTPTarget(u *url.URL) string {
	if u == nil {
		return ""
	}
	var b strings.Builder
	if u.Host != "" {
		scheme := strings.ToLower(u.Scheme)
		switch scheme {
		case "wss":
			scheme = "https"
		case "ws":
			scheme = "http"
		}
		if scheme != "" {
			b.WriteString(scheme)
			b.WriteString("://")
		}
		b.WriteString(u.Host)
	}
	b.WriteString(u.EscapedPath())
	if u.RawQuery != "" {
		b.WriteByte('?')
		b.WriteString(u.RawQuery)
	}
	return b.String()
}

// CanonicalHTTPRequestTarget returns the canonical HTTP target URI for req.
func CanonicalHTTPRequestTarget(req *http.Request) string {
	if req == nil || req.URL == nil {
		return ""
	}
	u := *req.URL
	u.User = nil
	u.Fragment = ""
	u.RawFragment = ""
	if req.Host != "" {
		u.Host = req.Host
	}
	if u.Scheme == "" {
		if req.TLS != nil {
			u.Scheme = "https"
		} else {
			u.Scheme = "http"
		}
	}
	return CanonicalHTTPTarget(&u)
}

// ApplyToHTTPHeader writes Authorization and (when present) DPoP headers to header,
// removing any stale DPoP header when authenticating with Bearer.
func (h RequestAuthHeaders) ApplyToHTTPHeader(header http.Header) {
	header.Set("Authorization", h.Authorization)
	if h.DPoP != "" {
		header.Set("DPoP", h.DPoP)
	} else {
		header.Del("DPoP")
	}
}

// SetHTTPHeaderAuth authenticates an HTTP request described by method and targetURL
// and writes the resulting Authorization and optional DPoP headers to header.
func SetHTTPHeaderAuth(ctx context.Context, header http.Header, method, targetURL string, src TokenSource, minDuration time.Duration, force bool) error {
	if header == nil {
		return fmt.Errorf("http header is required")
	}
	if method == "" {
		method = http.MethodGet
	}
	target := targetURL
	if parsed, err := url.Parse(targetURL); err == nil {
		target = CanonicalHTTPTarget(parsed)
	}
	hdrs, err := AuthenticateRequest(ctx, src, minDuration, force, RequestAuthBinding{
		Method: method,
		Target: target,
	})
	if err != nil {
		return err
	}
	hdrs.ApplyToHTTPHeader(header)
	return nil
}

// SetHTTPRequestAuth attaches Bearer or DPoP authentication headers to req.
func SetHTTPRequestAuth(ctx context.Context, req *http.Request, src TokenSource, minDuration time.Duration, force bool) error {
	if req == nil {
		return fmt.Errorf("http request is required")
	}
	method := req.Method
	if method == "" {
		method = http.MethodGet
	}
	hdrs, err := AuthenticateRequest(ctx, src, minDuration, force, RequestAuthBinding{
		Method: method,
		Target: CanonicalHTTPRequestTarget(req),
	})
	if err != nil {
		return err
	}
	hdrs.ApplyToHTTPHeader(req.Header)
	return nil
}

// AuthRoundTripper wraps base to attach Bearer or DPoP authentication headers from
// src to each outgoing HTTP request.
func AuthRoundTripper(src TokenSource, minDuration time.Duration, base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	if minDuration <= 0 {
		minDuration = 5 * time.Minute
	}
	return authRoundTripper{
		src:         src,
		minDuration: minDuration,
		base:        base,
	}
}

// NewHTTPClient returns an http.Client that authenticates outgoing requests using src
// (supporting both Bearer and DPoP TokenSources).
func NewHTTPClient(src TokenSource, minDuration time.Duration, base *http.Client) *http.Client {
	var out http.Client
	if base != nil {
		out = *base
	}
	out.Transport = AuthRoundTripper(src, minDuration, out.Transport)
	return &out
}

type authRoundTripper struct {
	src         TokenSource
	minDuration time.Duration
	base        http.RoundTripper
}

func (rt authRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	if err := SetHTTPRequestAuth(req.Context(), cloned, rt.src, rt.minDuration, false); err != nil {
		return nil, err
	}
	return rt.base.RoundTrip(cloned)
}
