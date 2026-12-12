package api

import (
	"context"
	"crypto/tls"
	"time"
)

type TokenSource interface {
	// IssueToken receives the minimum duration it should be active for. If
	// force is true, skip any token caches available.
	//
	// Returns a token used as a "Bearer token".
	IssueToken(ctx context.Context, minDuration time.Duration, force bool) (string, error)
}

type CertificateSource interface {
	// IssueCertificate receives the minimum duration it should be active for. If
	// force is true, skip any token caches available.
	//
	// Returns a public and private key certificate which can be used to authenticate as a tenant.
	IssueCertificate(ctx context.Context, minDuration time.Duration, force bool) (tls.Certificate, error)
}

type TokenAndCertificateSource interface {
	TokenSource
	CertificateSource
}

// RequestAuthBinding describes the request a proof-of-possession header is bound to.
type RequestAuthBinding struct {
	// Method is "GRPC" for gRPC calls, or the HTTP method (for example "POST" or "GET").
	Method string
	// Target is the full gRPC method (for example "/pkg.Service/Method") or canonical HTTP URL
	// (<scheme>://<host><escaped-path>[?<raw-query>], with no userinfo or fragment).
	Target string
	// BodySHA256 is an optional base64url-encoded SHA-256 digest of the request body.
	BodySHA256 string
}

// RequestAuthHeaders contains authentication headers for a single outgoing request.
type RequestAuthHeaders struct {
	// Authorization is the complete Authorization header value (for example "Bearer <tok>" or "DPoP <grant>").
	Authorization string
	// DPoP is the RFC 9449 DPoP proof header value when Authorization uses the DPoP scheme.
	DPoP string
}

// RequestAuthenticator is an optional interface that a TokenSource may implement to
// authenticate individual requests with proof-of-possession (such as RFC 9449 DPoP)
// instead of a static Bearer token.
type RequestAuthenticator interface {
	AuthenticateRequest(ctx context.Context, minDuration time.Duration, force bool, binding RequestAuthBinding) (RequestAuthHeaders, error)
}
