package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"namespacelabs.dev/integrations/api"
	"namespacelabs.dev/integrations/auth/workloadidentity"
	iamv1beta "namespacelabs.dev/integrations/proto/namespace/cloud/iam/v1beta"
	"namespacelabs.dev/integrations/proto/namespace/cloud/iam/v1beta/iamv1betaconnect"
)

func TestTenantCertificateSourceExchangesTenantToken(t *testing.T) {
	tokenSource := &testTokenSource{token: "nsct_test"}
	handler := &tenantCertificateHandler{t: t, expectedToken: tokenSource.token}
	path, serverHandler := iamv1betaconnect.NewTenantServiceHandler(handler)
	server := httptest.NewServer(serverHandler)
	defer server.Close()

	source := tenantCertificateSource{
		tokenSource: tokenSource,
		client: iamv1betaconnect.NewTenantServiceClient(
			server.Client(),
			server.URL,
		),
	}

	minDuration := 15 * time.Minute
	certificate, err := source.IssueCertificate(context.Background(), minDuration, true)
	assert.NoError(t, err)
	assert.Equal(t, minDuration, tokenSource.minDuration)
	assert.True(t, tokenSource.force)
	assert.NotEmpty(t, path)
	assert.Len(t, certificate.Certificate, 1)

	leaf, err := x509.ParseCertificate(certificate.Certificate[0])
	assert.NoError(t, err)
	privateKey, ok := certificate.PrivateKey.(*ecdsa.PrivateKey)
	assert.True(t, ok)
	assert.True(t, leaf.PublicKey.(*ecdsa.PublicKey).Equal(&privateKey.PublicKey))
}

type testTokenSource struct {
	token       string
	minDuration time.Duration
	force       bool
}

func (s *testTokenSource) IssueToken(_ context.Context, minDuration time.Duration, force bool) (string, error) {
	s.minDuration = minDuration
	s.force = force
	return s.token, nil
}

type tenantCertificateHandler struct {
	iamv1betaconnect.UnimplementedTenantServiceHandler
	t             *testing.T
	expectedToken string
}

func (h *tenantCertificateHandler) ExchangeTenantTokenForClientCert(_ context.Context, req *connect.Request[iamv1beta.ExchangeTenantTokenForClientCertRequest]) (*connect.Response[iamv1beta.ExchangeTenantTokenForClientCertResponse], error) {
	assert.Equal(h.t, "Bearer "+h.expectedToken, req.Header().Get("Authorization"))
	assert.Empty(h.t, req.Msg.Permissions)

	block, rest := pem.Decode([]byte(req.Msg.PublicKeyPem))
	assert.NotNil(h.t, block)
	assert.Empty(h.t, rest)
	assert.Equal(h.t, "PUBLIC KEY", block.Type)
	publicKey, err := x509.ParsePKIXPublicKey(block.Bytes)
	assert.NoError(h.t, err)
	assert.Equal(h.t, elliptic.P256(), publicKey.(*ecdsa.PublicKey).Curve)

	signer, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	assert.NoError(h.t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "tenant client"},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	certificateDER, err := x509.CreateCertificate(rand.Reader, template, template, publicKey, signer)
	assert.NoError(h.t, err)

	return connect.NewResponse(&iamv1beta.ExchangeTenantTokenForClientCertResponse{
		ClientCertificatePem: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificateDER})),
	}), nil
}

type testDPoPTokenSource struct {
	grant       string
	lastBinding api.RequestAuthBinding
}

func (s *testDPoPTokenSource) IssueToken(context.Context, time.Duration, bool) (string, error) {
	return s.grant, nil
}

func (s *testDPoPTokenSource) AuthenticateRequest(_ context.Context, _ time.Duration, _ bool, binding api.RequestAuthBinding) (api.RequestAuthHeaders, error) {
	s.lastBinding = binding
	return api.RequestAuthHeaders{
		Authorization: "DPoP " + s.grant,
		DPoP:          "dpop-proof-token",
	}, nil
}

type dpopCertificateHandler struct {
	iamv1betaconnect.UnimplementedTenantServiceHandler
	t             *testing.T
	expectedGrant string
	expectedDPoP  string
}

func (h *dpopCertificateHandler) ExchangeTenantTokenForClientCert(_ context.Context, req *connect.Request[iamv1beta.ExchangeTenantTokenForClientCertRequest]) (*connect.Response[iamv1beta.ExchangeTenantTokenForClientCertResponse], error) {
	assert.Equal(h.t, "DPoP "+h.expectedGrant, req.Header().Get("Authorization"))
	assert.Equal(h.t, h.expectedDPoP, req.Header().Get("DPoP"))

	block, _ := pem.Decode([]byte(req.Msg.PublicKeyPem))
	publicKey, err := x509.ParsePKIXPublicKey(block.Bytes)
	assert.NoError(h.t, err)
	signer, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	assert.NoError(h.t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "dpop client"},
		NotBefore:    time.Now().Add(-time.Minute),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, publicKey, signer)
	assert.NoError(h.t, err)
	return connect.NewResponse(&iamv1beta.ExchangeTenantTokenForClientCertResponse{
		ClientCertificatePem: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
	}), nil
}

func TestTenantCertificateSourceWithDPoP(t *testing.T) {
	tokenSource := &testDPoPTokenSource{grant: "nscy_test"}
	handler := &dpopCertificateHandler{t: t, expectedGrant: "nscy_test", expectedDPoP: "dpop-proof-token"}
	_, serverHandler := iamv1betaconnect.NewTenantServiceHandler(handler)
	server := httptest.NewServer(serverHandler)
	defer server.Close()

	source := tenantCertificateSource{
		tokenSource: tokenSource,
		endpoint:    server.URL,
		client:      iamv1betaconnect.NewTenantServiceClient(server.Client(), server.URL),
	}

	cert, err := source.IssueCertificate(context.Background(), 15*time.Minute, false)
	assert.NoError(t, err)
	assert.Len(t, cert.Certificate, 1)
	assert.Equal(t, "POST", tokenSource.lastBinding.Method)
	assert.Equal(t, server.URL+iamv1betaconnect.TenantServiceExchangeTenantTokenForClientCertProcedure, tokenSource.lastBinding.Target)
}

func TestExtractClaimsPQCWorkloadGrant(t *testing.T) {
	payload, err := json.Marshal(workloadidentity.GrantClaims{
		TokenID:        "tk_pqc_1",
		Issuer:         "https://compute.zrh2.namespaceapis.com",
		Audience:       "namespace:api",
		Subject:        "inst_123",
		IssuedAt:       1797000000,
		NotBefore:      1796999970,
		ExpiresAt:      1797000300,
		TenantID:       "tenant_xyz",
		OwnerID:        "owner_9",
		InstanceID:     "inst_123",
		WorkloadRegion: "zrh2",
		KeyCustody:     workloadidentity.KeyCustodyHostHeld,
	})
	assert.NoError(t, err)

	envBytes, err := json.Marshal(workloadidentity.GrantEnvelope{
		Version:   workloadidentity.EnvelopeVersion,
		Algorithm: workloadidentity.AlgorithmMLDSA65,
		KeyID:     "issuer_kid",
		Payload:   payload,
		Signature: []byte("sig"),
	})
	assert.NoError(t, err)

	grant := workloadidentity.GrantPrefix + base64.RawURLEncoding.EncodeToString(envBytes)
	claims, err := ExtractClaims(grant)
	if assert.NoError(t, err) {
		assert.Equal(t, "tenant_xyz", claims.TenantID)
		assert.Equal(t, "inst_123", claims.InstanceID)
		assert.Equal(t, "owner_9", claims.OwnerID)
		assert.Equal(t, "zrh2", claims.WorkloadRegion)
		assert.Equal(t, "tk_pqc_1", claims.ID)
		assert.Equal(t, "https://compute.zrh2.namespaceapis.com", claims.Issuer)
		assert.Equal(t, int64(1797000300), claims.ExpiresAt.Unix())
	}
}
