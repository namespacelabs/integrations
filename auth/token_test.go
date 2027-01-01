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
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/timestamppb"
	"namespacelabs.dev/integrations/api"
	"namespacelabs.dev/integrations/auth/workloadidentity"
	iamv1beta "namespacelabs.dev/integrations/proto/namespace/cloud/iam/v1beta"
	"namespacelabs.dev/integrations/proto/namespace/cloud/iam/v1beta/iamv1betaconnect"
	sessions "namespacelabs.dev/integrations/proto/namespace/private/sessions"
	workloadpb "namespacelabs.dev/integrations/proto/namespace/workload"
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
		client:      iamv1betaconnect.NewTenantServiceClient(server.Client(), server.URL),
	}

	cert, err := source.IssueCertificate(context.Background(), 15*time.Minute, false)
	assert.NoError(t, err)
	assert.Len(t, cert.Certificate, 1)
	assert.Equal(t, "GRPC", tokenSource.lastBinding.Method)
	assert.Equal(t, iamv1betaconnect.TenantServiceExchangeTenantTokenForClientCertProcedure, tokenSource.lastBinding.Target)
}

func TestExtractClaimsPQCWorkloadGrant(t *testing.T) {
	payload, err := json.Marshal(workloadidentity.GrantClaims{
		TokenID:        "tk_pqc_1",
		Issuer:         "https://compute.zrh2.namespaceapis.com",
		Audience:       "namespaceapis.com",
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

type stubWorkloadHost struct {
	workloadpb.UnimplementedInstanceKeysServer
	workloadpb.UnimplementedWorkloadIdentityServer

	pubKey []byte
	keyID  string
	grant  string
}

func (s *stubWorkloadHost) GetPublicKey(_ context.Context, _ *workloadpb.GetPublicKeyRequest) (*workloadpb.InstanceKey, error) {
	return &workloadpb.InstanceKey{
		KeyId:     s.keyID,
		Algorithm: workloadpb.KeyAlgorithm_KEY_ALGORITHM_ML_DSA_44,
		PublicKey: s.pubKey,
		CreatedAt: timestamppb.New(time.Now().UTC()),
	}, nil
}

func (s *stubWorkloadHost) Sign(_ context.Context, _ *workloadpb.SignRequest) (*workloadpb.SignResponse, error) {
	return &workloadpb.SignResponse{
		Signature: make([]byte, workloadidentity.MLDSA44SignatureSize),
	}, nil
}

func (s *stubWorkloadHost) FetchCredential(_ context.Context, req *workloadpb.FetchCredentialRequest) (*workloadpb.FetchCredentialResponse, error) {
	return &workloadpb.FetchCredentialResponse{
		Credential: s.grant + ":" + req.GetAudience(),
		ExpiresAt:  timestamppb.New(time.Now().UTC().Add(5 * time.Minute)),
	}, nil
}

func startStubWorkloadHost(t *testing.T, grant string) string {
	t.Helper()
	pub := make([]byte, workloadidentity.MLDSA44PublicKeySize)
	pub[0] = 0x55
	stub := &stubWorkloadHost{
		pubKey: pub,
		keyID:  workloadidentity.KeyID(pub),
		grant:  grant,
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	srv := grpc.NewServer()
	workloadpb.RegisterInstanceKeysServer(srv, stub)
	workloadpb.RegisterWorkloadIdentityServer(srv, stub)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return lis.Addr().String()
}

func TestLoadWorkloadCredentialsByMetadataMode(t *testing.T) {
	endpoint := startStubWorkloadHost(t, "nscy_live_grant")

	t.Run("static mode loads token file", func(t *testing.T) {
		dir := t.TempDir()
		tokPath := filepath.Join(dir, "token.json")
		mdPath := filepath.Join(dir, "metadata.json")
		assert.NoError(t, os.WriteFile(tokPath, []byte(`{"bearer_token":"nsct_static"}`), 0o600))
		assert.NoError(t, os.WriteFile(mdPath, []byte(`{"host_control_endpoint":"`+endpoint+`","workload_auth_mode":"static"}`), 0o600))

		t.Setenv("NSC_TOKEN_FILE", tokPath)
		t.Setenv(workloadidentity.MetadataFileEnvVar, mdPath)
		t.Setenv(workloadidentity.EndpointEnvVar, "")

		for _, loader := range []func() (api.TokenSource, error){LoadWorkloadToken, LoadDefaults} {
			src, err := loader()
			if !assert.NoError(t, err) {
				return
			}
			hdrs := http.Header{}
			assert.NoError(t, api.SetHTTPHeaderAuth(context.Background(), hdrs, http.MethodPost, "https://api.example/rpc", src, time.Minute, false))
			assert.Equal(t, "Bearer nsct_static", hdrs.Get("Authorization"))
			assert.Empty(t, hdrs.Get("DPoP"))
		}
	})

	t.Run("dpop mode uses host workload identity even when token file is set or absent", func(t *testing.T) {
		dir := t.TempDir()
		tokPath := filepath.Join(dir, "token.json")
		mdPath := filepath.Join(dir, "metadata.json")
		assert.NoError(t, os.WriteFile(mdPath, []byte(`{"host_control_endpoint":"`+endpoint+`","workload_auth_mode":"dpop"}`), 0o600))

		t.Setenv("NSC_TOKEN_FILE", tokPath) // intentionally absent on disk
		t.Setenv(workloadidentity.MetadataFileEnvVar, mdPath)
		t.Setenv(workloadidentity.EndpointEnvVar, "")

		for _, loader := range []func() (api.TokenSource, error){LoadWorkloadToken, LoadDefaults} {
			src, err := loader()
			if !assert.NoError(t, err) {
				return
			}
			hdrs := http.Header{}
			assert.NoError(t, api.SetHTTPHeaderAuth(context.Background(), hdrs, http.MethodPost, "https://api.example/rpc", src, time.Minute, false))
			assert.Equal(t, "DPoP nscy_live_grant:namespaceapis.com", hdrs.Get("Authorization"))
			assert.NotEmpty(t, hdrs.Get("DPoP"))
		}
	})

	t.Run("explicit token file without metadata env reads sibling metadata", func(t *testing.T) {
		dir := t.TempDir()
		tokPath := filepath.Join(dir, "token.json")
		assert.NoError(t, os.WriteFile(tokPath, []byte(`{"bearer_token":"nsct_custom"}`), 0o600))

		t.Setenv("NSC_TOKEN_FILE", tokPath)
		t.Setenv(workloadidentity.MetadataFileEnvVar, "")
		t.Setenv(workloadidentity.EndpointEnvVar, "")

		src, err := LoadDefaults()
		if assert.NoError(t, err) {
			tok, err := src.IssueToken(context.Background(), time.Minute, false)
			assert.NoError(t, err)
			assert.Equal(t, "nsct_custom", tok)
		}
	})

	t.Run("invalid workload_auth_mode fails closed", func(t *testing.T) {
		dir := t.TempDir()
		tokPath := filepath.Join(dir, "token.json")
		mdPath := filepath.Join(dir, "metadata.json")
		assert.NoError(t, os.WriteFile(tokPath, []byte(`{"bearer_token":"nsct_static"}`), 0o600))
		assert.NoError(t, os.WriteFile(mdPath, []byte(`{"workload_auth_mode":"bogus"}`), 0o600))

		t.Setenv("NSC_TOKEN_FILE", tokPath)
		t.Setenv(workloadidentity.MetadataFileEnvVar, mdPath)

		_, err := LoadWorkloadToken()
		assert.Error(t, err)
		_, err = LoadDefaults()
		assert.Error(t, err)
	})
}

func TestIssueTokenReplacesInvalidCache(t *testing.T) {
	session := unsignedToken("st_", "tenant", time.Now().Add(24*time.Hour))
	fresh := unsignedToken("nsct_", "tenant", time.Now().Add(time.Hour))

	for name, cached := range map[string]string{
		"empty":     "",
		"truncated": fresh[:20],
		"garbage":   "invalid",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			cachePath := filepath.Join(dir, "token.cache")
			assert.NoError(t, os.WriteFile(cachePath, []byte(cached), 0600))

			client := &fakeSessionsClient{token: fresh}
			token := &loadedToken{SessionToken: session, dir: dir, debugLog: io.Discard, sessionsClient: client}

			got, err := token.IssueToken(context.Background(), 5*time.Minute, false)
			assert.NoError(t, err)
			assert.Equal(t, fresh, got)

			contents, err := os.ReadFile(cachePath)
			assert.NoError(t, err)
			assert.Equal(t, fresh, string(contents))

			_, err = token.IssueToken(context.Background(), 5*time.Minute, false)
			assert.NoError(t, err)
			assert.EqualValues(t, 1, client.issued.Load(), "second call should be served from the cache")
		})
	}
}

func TestIssueTokenReplacesCacheAtomically(t *testing.T) {
	session := unsignedToken("st_", "tenant", time.Now().Add(24*time.Hour))
	expired := unsignedToken("nsct_", "tenant", time.Now().Add(-time.Hour))
	fresh := unsignedToken("nsct_", "tenant", time.Now().Add(time.Hour))

	dir := t.TempDir()
	cachePath := filepath.Join(dir, "token.cache")
	assert.NoError(t, os.WriteFile(cachePath, []byte(expired), 0600))

	// A reader that opened the cache before it is replaced must still see a complete token.
	reader, err := os.Open(cachePath)
	assert.NoError(t, err)
	defer reader.Close()

	token := &loadedToken{SessionToken: session, dir: dir, debugLog: io.Discard, sessionsClient: &fakeSessionsClient{token: fresh}}
	got, err := token.IssueToken(context.Background(), 5*time.Minute, false)
	assert.NoError(t, err)
	assert.Equal(t, fresh, got)

	contents, err := io.ReadAll(reader)
	assert.NoError(t, err)
	assert.Equal(t, expired, string(contents))

	entries, err := os.ReadDir(dir)
	assert.NoError(t, err)
	assert.Len(t, entries, 1, "temporary files should not be left behind")
}

func unsignedToken(prefix, tenantID string, expiresAt time.Time) string {
	enc := base64.RawURLEncoding.EncodeToString
	header := enc([]byte(`{"alg":"none","typ":"JWT"}`))
	payload := enc([]byte(fmt.Sprintf(`{"tenant_id":%q,"exp":%d}`, tenantID, expiresAt.Unix())))
	return prefix + header + "." + payload + ".c2ln"
}

type fakeSessionsClient struct {
	sessions.UserSessionsServiceClient
	token  string
	issued atomic.Int32
}

func (c *fakeSessionsClient) IssueTenantTokenFromSession(context.Context, *sessions.IssueTenantTokenFromSessionRequest, ...grpc.CallOption) (*sessions.IssueTenantTokenFromSessionResponse, error) {
	c.issued.Add(1)
	return &sessions.IssueTenantTokenFromSessionResponse{TenantToken: c.token}, nil
}
