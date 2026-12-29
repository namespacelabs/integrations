package workloadidentity

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
	"namespacelabs.dev/integrations/api"
	workloadpb "namespacelabs.dev/integrations/proto/namespace/workload"
)

type testHostServer struct {
	workloadpb.UnimplementedInstanceKeysServer
	workloadpb.UnimplementedWorkloadIdentityServer

	mu          sync.Mutex
	keyID       string
	pubKey      []byte
	createdAt   time.Time
	issuerURL   string
	keyCert     string
	certCalls   int
	signCalls   int
	fetchCalls  int
	lastSignCtx string
	fetchFn     func(audience, keyID string) (string, time.Time, error)
}

func newTestHostServer(t *testing.T, seed byte) (*testHostServer, *grpc.ClientConn) {
	t.Helper()
	cert, err := json.Marshal(KeyCertEnvelope{
		Version: EnvelopeVersion, Algorithm: AlgorithmMLDSA65,
		Payload: []byte(`{"instance_id":"inst_alpha"}`),
	})
	assert.NoError(t, err)
	h := &testHostServer{
		issuerURL: "https://compute.zrh2.namespaceapis.com",
		keyCert:   base64.RawURLEncoding.EncodeToString(cert),
	}
	h.rotateKey(seed)
	h.fetchFn = func(audience, keyID string) (string, time.Time, error) {
		return makeTestGrant(audience, keyID, time.Now().UTC().Add(5*time.Minute)), time.Now().UTC().Add(5 * time.Minute), nil
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if !assert.NoError(t, err) {
		t.FailNow()
	}

	srv := grpc.NewServer()
	workloadpb.RegisterInstanceKeysServer(srv, h)
	workloadpb.RegisterWorkloadIdentityServer(srv, h)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	t.Cleanup(func() { _ = conn.Close() })
	return h, conn
}

func (h *testHostServer) rotateKey(seed byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	pub := bytes.Repeat([]byte{seed}, MLDSA44PublicKeySize)
	h.pubKey = pub
	h.keyID = KeyID(pub)
	h.createdAt = time.Unix(1797000000, 123456000).UTC()
}

func (h *testHostServer) keyProtoLocked() *workloadpb.InstanceKey {
	return &workloadpb.InstanceKey{
		KeyId:     h.keyID,
		Algorithm: workloadpb.KeyAlgorithm_KEY_ALGORITHM_ML_DSA_44,
		PublicKey: append([]byte(nil), h.pubKey...),
		CreatedAt: timestamppb.New(h.createdAt),
	}
}

func (h *testHostServer) GetPublicKey(_ context.Context, req *workloadpb.GetPublicKeyRequest) (*workloadpb.InstanceKey, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if req.GetKeyId() != "" && req.GetKeyId() != h.keyID {
		return nil, status.Error(codes.NotFound, "instance key not found")
	}
	return h.keyProtoLocked(), nil
}

func (h *testHostServer) GetKeyCertificate(_ context.Context, req *workloadpb.GetKeyCertificateRequest) (*workloadpb.KeyCertificate, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if req.GetKeyId() != "" && req.GetKeyId() != h.keyID {
		return nil, status.Error(codes.NotFound, "instance key not found")
	}
	h.certCalls++
	return &workloadpb.KeyCertificate{
		Key:         h.keyProtoLocked(),
		Certificate: h.keyCert,
		Issuer:      h.issuerURL,
	}, nil
}

func (h *testHostServer) Sign(_ context.Context, req *workloadpb.SignRequest) (*workloadpb.SignResponse, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if req.GetKeyId() != h.keyID {
		return nil, status.Error(codes.NotFound, "instance key not found")
	}
	h.signCalls++
	h.lastSignCtx = req.GetContext()
	return &workloadpb.SignResponse{
		Signature: deterministicSig(req.GetKeyId(), req.GetContext(), req.GetMessage()),
	}, nil
}

func (h *testHostServer) FetchCredential(_ context.Context, req *workloadpb.FetchCredentialRequest) (*workloadpb.FetchCredentialResponse, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if req.GetKeyId() != h.keyID {
		return nil, status.Error(codes.NotFound, "instance key not found")
	}
	h.fetchCalls++
	cred, exp, err := h.fetchFn(req.GetAudience(), req.GetKeyId())
	if err != nil {
		return nil, err
	}
	return &workloadpb.FetchCredentialResponse{
		Credential: cred,
		ExpiresAt:  timestamppb.New(exp),
	}, nil
}

type rawBytesMsg struct{ data []byte }

func (m *rawBytesMsg) Marshal() ([]byte, error) { return m.data, nil }
func (m *rawBytesMsg) Unmarshal(b []byte) error { m.data = append([]byte(nil), b...); return nil }
func (m *rawBytesMsg) Reset()                   { m.data = nil }
func (m *rawBytesMsg) String() string           { return "" }
func (m *rawBytesMsg) ProtoMessage()            {}

func deterministicSig(keyID, sigCtx string, msg []byte) []byte {
	sum := sha256.Sum256(append([]byte(keyID+"|"+sigCtx+"|"), msg...))
	sig := make([]byte, MLDSA44SignatureSize)
	copy(sig, sum[:])
	return sig
}

func makeTestGrant(audience, keyID string, exp time.Time) string {
	payload, _ := json.Marshal(GrantClaims{
		TokenID:        "tk_test123",
		Issuer:         "https://compute.zrh2.namespaceapis.com",
		Audience:       audience,
		Subject:        "inst_alpha",
		IssuedAt:       exp.Add(-5 * time.Minute).Unix(),
		NotBefore:      exp.Add(-5*time.Minute - 30*time.Second).Unix(),
		ExpiresAt:      exp.Unix(),
		TenantID:       "tenant_acme",
		OwnerID:        "owner_1",
		InstanceID:     "inst_alpha",
		WorkloadRegion: "zrh2",
		KeyCustody:     KeyCustodyHostHeld,
		Confirmation: HolderKey{
			Algorithm: AlgorithmMLDSA44,
			KeyID:     keyID,
		},
	})
	env, _ := json.Marshal(GrantEnvelope{
		Version:   EnvelopeVersion,
		Algorithm: AlgorithmMLDSA65,
		KeyID:     "issuer_kid_1",
		Payload:   payload,
		Signature: []byte("sig"),
	})
	return GrantPrefix + base64.RawURLEncoding.EncodeToString(env)
}

func TestDiscoverEndpointPrecedence(t *testing.T) {
	metadataSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "application/json", r.Header.Get("Accept"))
		_, _ = w.Write([]byte(`{"host_control_endpoint":"169.254.1.1:2004"}`))
	}))
	defer metadataSrv.Close()

	// 1. Falls back to the instance metadata service when env and metadata file are absent.
	t.Setenv(EndpointEnvVar, "")
	ep, err := DiscoverEndpointWithOptions(context.Background(), DiscoverOptions{
		MetadataPath: filepath.Join(t.TempDir(), "missing.json"),
		MetadataURL:  metadataSrv.URL,
		HTTPClient:   metadataSrv.Client(),
	})
	assert.NoError(t, err)
	assert.Equal(t, "169.254.1.1:2004", ep)

	// 2. metadata.json overrides the instance metadata service when host_control_endpoint is present.
	mdPath := filepath.Join(t.TempDir(), "metadata.json")
	assert.NoError(t, os.WriteFile(mdPath, []byte(`{"host_control_endpoint":"169.254.2.2:2004"}`), 0o600))
	ep, err = DiscoverEndpointWithOptions(context.Background(), DiscoverOptions{
		MetadataPath: mdPath,
		MetadataURL:  metadataSrv.URL,
		HTTPClient:   metadataSrv.Client(),
	})
	assert.NoError(t, err)
	assert.Equal(t, "169.254.2.2:2004", ep)

	// 3. Env var takes precedence over both.
	t.Setenv(EndpointEnvVar, "127.0.0.1:9999")
	ep, err = DiscoverEndpointWithOptions(context.Background(), DiscoverOptions{
		MetadataPath: mdPath,
		MetadataURL:  metadataSrv.URL,
		HTTPClient:   metadataSrv.Client(),
	})
	assert.NoError(t, err)
	assert.Equal(t, "127.0.0.1:9999", ep)
}

func TestDiscoverMetadataAndAuthMode(t *testing.T) {
	metadataSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"host_control_endpoint":"169.254.1.1:2004","workload_auth_mode":"dpop"}`))
	}))
	defer metadataSrv.Close()

	t.Setenv(EndpointEnvVar, "")

	md, err := DiscoverMetadataWithOptions(context.Background(), DiscoverOptions{
		MetadataPath: filepath.Join(t.TempDir(), "missing.json"),
		MetadataURL:  metadataSrv.URL,
		HTTPClient:   metadataSrv.Client(),
	})
	if assert.NoError(t, err) {
		assert.Equal(t, "169.254.1.1:2004", md.HostControlEndpoint)
		assert.Equal(t, WorkloadAuthModeDPoP, md.WorkloadAuthMode)
	}

	mdPath := filepath.Join(t.TempDir(), "metadata.json")
	assert.NoError(t, os.WriteFile(mdPath, []byte(`{"host_control_endpoint":"169.254.2.2:2004","workload_auth_mode":"static"}`), 0o600))
	md, err = DiscoverMetadataWithOptions(context.Background(), DiscoverOptions{
		MetadataPath: mdPath,
		MetadataURL:  metadataSrv.URL,
		HTTPClient:   metadataSrv.Client(),
	})
	if assert.NoError(t, err) {
		assert.Equal(t, "169.254.2.2:2004", md.HostControlEndpoint)
		assert.Equal(t, WorkloadAuthModeStatic, md.WorkloadAuthMode)
	}

	badPath := filepath.Join(t.TempDir(), "bad.json")
	assert.NoError(t, os.WriteFile(badPath, []byte(`{"workload_auth_mode":"unknown"}`), 0o600))
	_, err = ReadMetadataFile(badPath)
	assert.Error(t, err)
}

func TestClientKeysSignedEnvelopesAndPoP(t *testing.T) {
	host, conn := newTestHostServer(t, 0x42)
	client := NewClient(conn)

	key, err := client.GetPublicKey(context.Background(), "")
	assert.NoError(t, err)
	assert.Equal(t, host.keyID, key.KeyID)
	assert.Equal(t, AlgorithmMLDSA44, key.Algorithm)
	assert.Equal(t, host.pubKey, key.PublicKey)
	assert.Equal(t, host.createdAt, key.CreatedAt)

	// Reserved issuer contexts are rejected before calling the host.
	_, err = client.Sign(context.Background(), key.KeyID, []byte("hello"), GrantSignatureContext)
	assert.Error(t, err)
	_, err = client.Sign(context.Background(), key.KeyID, []byte("hello"), KeyCertSignatureContext)
	assert.Error(t, err)

	// SignValue and SignDetached call GetKeyCertificate to bind issuer and guarantee persistence.
	inlineEnv, err := client.SignValue(context.Background(), "", []byte("artifact-digest"), "custom.attest.v1")
	assert.NoError(t, err)
	assert.Equal(t, 1, host.certCalls)
	parsedInline, err := ParseSignedEnvelope(inlineEnv)
	assert.NoError(t, err)
	assert.Equal(t, host.issuerURL, parsedInline.Issuer)
	assert.Equal(t, "inst_alpha", parsedInline.InstanceID)
	assert.Equal(t, key.KeyID, parsedInline.KeyID)
	assert.Equal(t, "custom.attest.v1", parsedInline.Context)
	assert.Equal(t, []byte("artifact-digest"), parsedInline.Payload)
	assert.Equal(t, deterministicSig(key.KeyID, "custom.attest.v1", []byte("artifact-digest")), parsedInline.Signature)

	detachedEnv, err := client.SignDetached(context.Background(), key.KeyID, []byte("artifact-digest"), "custom.attest.v1")
	assert.NoError(t, err)
	parsedDetached, err := ParseSignedEnvelope(detachedEnv)
	assert.NoError(t, err)
	assert.Empty(t, parsedDetached.Payload)
	assert.Equal(t, "inst_alpha", parsedDetached.InstanceID)
	assert.Equal(t, parsedInline.Signature, parsedDetached.Signature)

	// Reserved protocol context (including PoP) is rejected for SignValue.
	_, err = client.SignValue(context.Background(), "", []byte("x"), PoPSignatureContext)
	assert.Error(t, err)

	// SignPoP produces an RFC 9449 DPoP proof bound to grant, method, target, and body hash.
	grant := makeTestGrant("namespaceapis.com", key.KeyID, time.Now().UTC().Add(5*time.Minute))
	proof1, err := client.SignPoP(context.Background(), key.KeyID, grant, api.RequestAuthBinding{
		Method:     "POST",
		Target:     "https://api.example.com/v1/call?a=1",
		BodySHA256: "bodyhash",
	})
	assert.NoError(t, err)
	assert.Equal(t, PoPSignatureContext, host.lastSignCtx)

	proof2, err := client.SignPoP(context.Background(), key.KeyID, grant, api.RequestAuthBinding{
		Method: "POST",
		Target: "https://api.example.com/v1/call?a=1",
	})
	assert.NoError(t, err)

	env1, claims1 := decodePoP(t, proof1)
	_, claims2 := decodePoP(t, proof2)
	assert.Equal(t, EnvelopeVersion, env1.Version)
	assert.Equal(t, AlgorithmMLDSA44, env1.Algorithm)
	assert.Equal(t, key.KeyID, env1.KeyID)
	assert.Equal(t, "POST", claims1.Method)
	assert.Equal(t, "https://api.example.com/v1/call?a=1", claims1.Target)
	assert.Equal(t, TokenHash(grant), claims1.TokenHash)
	assert.Equal(t, "bodyhash", claims1.BodySHA256)
	assert.NotEmpty(t, claims1.JTI)
	assert.NotEqual(t, claims1.JTI, claims2.JTI)
}

func TestTokenSourceCachingRefreshFallbackAndHostRestart(t *testing.T) {
	host, conn := newTestHostServer(t, 0x11)
	client := NewClient(conn)

	now := time.Unix(1797000000, 0).UTC()
	client.now = func() time.Time { return now }

	host.fetchFn = func(audience, keyID string) (string, time.Time, error) {
		return makeTestGrant(audience, keyID, now.Add(5*time.Minute)), now.Add(5 * time.Minute), nil
	}

	ts := client.TokenSource("namespaceapis.com")

	// Multiple calls with legacy 5m minDuration still reuse the cached 5m grant.
	h1, err := ts.AuthenticateRequest(context.Background(), 5*time.Minute, false, api.RequestAuthBinding{
		Method: "GRPC",
		Target: "/svc.Test/One",
	})
	assert.NoError(t, err)
	h2, err := ts.AuthenticateRequest(context.Background(), 5*time.Minute, false, api.RequestAuthBinding{
		Method: "GRPC",
		Target: "/svc.Test/Two",
	})
	assert.NoError(t, err)
	assert.Equal(t, h1.Authorization, h2.Authorization)
	assert.NotEqual(t, h1.DPoP, h2.DPoP)
	assert.Equal(t, 1, host.fetchCalls)

	// Inside the 30s refresh margin, transient refresh failure falls back to unexpired cached grant.
	now = now.Add(4*time.Minute + 40*time.Second)
	host.mu.Lock()
	host.fetchFn = func(string, string) (string, time.Time, error) {
		return "", time.Time{}, status.Error(codes.Unavailable, "controller down")
	}
	host.mu.Unlock()

	h3, err := ts.AuthenticateRequest(context.Background(), 5*time.Minute, false, api.RequestAuthBinding{
		Method: "GRPC",
		Target: "/svc.Test/Three",
	})
	assert.NoError(t, err)
	assert.Equal(t, h1.Authorization, h3.Authorization)
	assert.Equal(t, 2, host.fetchCalls)

	// Once expired, refresh failure is returned instead of serving an expired grant.
	now = now.Add(25 * time.Second)
	_, err = ts.AuthenticateRequest(context.Background(), 5*time.Minute, false, api.RequestAuthBinding{
		Method: "GRPC",
		Target: "/svc.Test/Four",
	})
	assert.Equal(t, codes.Unavailable, status.Code(err))

	// Restore issuer and simulate vmhost restart rotating the in-memory key.
	host.mu.Lock()
	host.fetchFn = func(audience, keyID string) (string, time.Time, error) {
		return makeTestGrant(audience, keyID, now.Add(5*time.Minute)), now.Add(5 * time.Minute), nil
	}
	host.mu.Unlock()

	h4, err := ts.AuthenticateRequest(context.Background(), 5*time.Minute, false, api.RequestAuthBinding{
		Method: "GRPC",
		Target: "/svc.Test/Recovered",
	})
	assert.NoError(t, err)

	// Rotate host key while grant is cached: Sign hits NotFound and TokenSource transparently recovers.
	oldKID := host.keyID
	host.rotateKey(0x99)
	newKID := host.keyID
	assert.NotEqual(t, oldKID, newKID)

	h5, err := ts.AuthenticateRequest(context.Background(), 5*time.Minute, false, api.RequestAuthBinding{
		Method: "GRPC",
		Target: "/svc.Test/AfterRestart",
	})
	assert.NoError(t, err)
	assert.NotEqual(t, h4.Authorization, h5.Authorization)
	popEnv, _ := decodePoP(t, h5.DPoP)
	assert.Equal(t, newKID, popEnv.KeyID)
}

func TestPerRPCCredentialsAttachesDPoPMetadata(t *testing.T) {
	_, hostConn := newTestHostServer(t, 0x55)
	client := NewClient(hostConn)

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if !assert.NoError(t, err) {
		return
	}
	var gotAuth, gotDPoP string
	protected := grpc.NewServer(grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		md, _ := metadata.FromIncomingContext(stream.Context())
		if v := md.Get("authorization"); len(v) > 0 {
			gotAuth = v[0]
		}
		if v := md.Get(PoPHeader); len(v) > 0 {
			gotDPoP = v[0]
		}
		var req rawBytesMsg
		_ = stream.RecvMsg(&req)
		return stream.SendMsg(&rawBytesMsg{})
	}))
	go func() { _ = protected.Serve(lis) }()
	t.Cleanup(protected.Stop)

	conn, err := grpc.NewClient(
		lis.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithPerRPCCredentials(client.PerRPCCredentials("namespaceapis.com", TransportSecurityOptional)),
	)
	if !assert.NoError(t, err) {
		return
	}
	t.Cleanup(func() { _ = conn.Close() })

	var resp rawBytesMsg
	err = conn.Invoke(context.Background(), "/namespace.cloud.compute.v1beta.ComputeService/ListInstances", &rawBytesMsg{}, &resp)
	assert.NoError(t, err)
	assert.Contains(t, gotAuth, "DPoP "+GrantPrefix)
	_, claims := decodePoP(t, gotDPoP)
	assert.Equal(t, "GRPC", claims.Method)
	assert.Equal(t, "/namespace.cloud.compute.v1beta.ComputeService/ListInstances", claims.Target)
}

func decodePoP(t *testing.T, raw string) (PoPEnvelope, PoPClaims) {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if !assert.NoError(t, err) {
		t.FailNow()
	}
	var env PoPEnvelope
	if !assert.NoError(t, json.Unmarshal(b, &env)) {
		t.FailNow()
	}
	var claims PoPClaims
	if !assert.NoError(t, json.Unmarshal(env.Payload, &claims)) {
		t.FailNow()
	}
	return env, claims
}
