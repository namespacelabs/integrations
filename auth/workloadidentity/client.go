package workloadidentity

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"namespacelabs.dev/integrations/api"
	workloadpb "namespacelabs.dev/integrations/proto/namespace/workload"
)

const (
	EndpointEnvVar          = "NSC_HOST_CONTROL_ENDPOINT"
	MetadataFileEnvVar      = "NSC_METADATA_FILE"
	DefaultMetadataPath     = "/var/run/nsc/metadata.json"
	DefaultMetadataURL      = "http://169.254.169.42/latest"
	DefaultAudience         = "namespaceapis.com"
	credentialRefreshMargin = 30 * time.Second
)

type WorkloadAuthMode string

const (
	WorkloadAuthModeStatic WorkloadAuthMode = "static"
	WorkloadAuthModeDPoP   WorkloadAuthMode = "dpop"
)

type InstanceMetadata struct {
	HostControlEndpoint string           `json:"host_control_endpoint"`
	WorkloadAuthMode    WorkloadAuthMode `json:"workload_auth_mode"`
}

type InstanceKey struct {
	KeyID     string
	Algorithm string
	PublicKey []byte
	CreatedAt time.Time
}

type KeyCertificate struct {
	Key         InstanceKey
	Certificate string
	Issuer      string
}

type IssuedCredential struct {
	Credential string
	ExpiresAt  time.Time
}

type Client struct {
	Keys     workloadpb.InstanceKeysClient
	Identity workloadpb.WorkloadIdentityClient

	closer func() error
	now    func() time.Time
}

type DiscoverOptions struct {
	MetadataPath string
	MetadataURL  string
	HTTPClient   *http.Client
}

// DiscoverMetadata reads instance metadata from metadata.json and falls back
// to the instance metadata service when fields are absent.
func DiscoverMetadata(ctx context.Context) (InstanceMetadata, error) {
	return DiscoverMetadataWithOptions(ctx, DiscoverOptions{})
}

func DiscoverMetadataWithOptions(ctx context.Context, opts DiscoverOptions) (InstanceMetadata, error) {
	mdPath := resolveMetadataPath(opts.MetadataPath)

	md, err := ReadMetadataFile(mdPath)
	if err != nil && !os.IsNotExist(err) {
		return InstanceMetadata{}, fmt.Errorf("read %s: %w", mdPath, err)
	}

	if ep := strings.TrimSpace(os.Getenv(EndpointEnvVar)); ep != "" {
		md.HostControlEndpoint = ep
	}

	if md.HostControlEndpoint != "" && md.WorkloadAuthMode != "" {
		return md, nil
	}

	mdURL := opts.MetadataURL
	if mdURL == "" {
		mdURL = DefaultMetadataURL
	}
	remote, err := readMetadataFromURL(ctx, mdURL, opts.HTTPClient)
	if err != nil {
		if md.HostControlEndpoint != "" || md.WorkloadAuthMode != "" {
			return md, nil
		}
		return InstanceMetadata{}, fmt.Errorf("discover instance metadata: %w", err)
	}
	if md.HostControlEndpoint == "" {
		md.HostControlEndpoint = remote.HostControlEndpoint
	}
	if md.WorkloadAuthMode == "" {
		md.WorkloadAuthMode = remote.WorkloadAuthMode
	}
	return md, nil
}

// DiscoverEndpoint locates the host control gRPC endpoint inside a Namespace
// instance by checking NSC_HOST_CONTROL_ENDPOINT, metadata.json, and the
// instance metadata service in order.
func DiscoverEndpoint(ctx context.Context) (string, error) {
	return DiscoverEndpointWithOptions(ctx, DiscoverOptions{})
}

func DiscoverEndpointWithOptions(ctx context.Context, opts DiscoverOptions) (string, error) {
	if ep := strings.TrimSpace(os.Getenv(EndpointEnvVar)); ep != "" {
		return ep, nil
	}

	mdPath := resolveMetadataPath(opts.MetadataPath)
	if md, err := ReadMetadataFile(mdPath); err == nil && md.HostControlEndpoint != "" {
		return md.HostControlEndpoint, nil
	} else if err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("read %s: %w", mdPath, err)
	}

	mdURL := opts.MetadataURL
	if mdURL == "" {
		mdURL = DefaultMetadataURL
	}
	remote, err := readMetadataFromURL(ctx, mdURL, opts.HTTPClient)
	if err != nil {
		return "", fmt.Errorf("discover host control endpoint: %w", err)
	}
	if remote.HostControlEndpoint == "" {
		return "", errors.New("host_control_endpoint missing from instance metadata")
	}
	return remote.HostControlEndpoint, nil
}

func resolveMetadataPath(override string) string {
	if override != "" {
		return override
	}
	if envPath := strings.TrimSpace(os.Getenv(MetadataFileEnvVar)); envPath != "" {
		return envPath
	}
	return DefaultMetadataPath
}

// ReadMetadataFile reads and validates workload identity fields from a local
// metadata.json file.
func ReadMetadataFile(path string) (InstanceMetadata, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return InstanceMetadata{}, err
	}
	return parseInstanceMetadata(raw)
}

func readMetadataFromURL(ctx context.Context, metadataURL string, httpClient *http.Client) (InstanceMetadata, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, metadataURL, nil)
	if err != nil {
		return InstanceMetadata{}, err
	}
	req.Header.Set("Accept", "application/json")
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return InstanceMetadata{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return InstanceMetadata{}, fmt.Errorf("instance metadata service returned %s", resp.Status)
	}
	var raw json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return InstanceMetadata{}, err
	}
	return parseInstanceMetadata(raw)
}

func parseInstanceMetadata(raw []byte) (InstanceMetadata, error) {
	var md InstanceMetadata
	if err := json.Unmarshal(raw, &md); err != nil {
		return InstanceMetadata{}, err
	}
	md.HostControlEndpoint = strings.TrimSpace(md.HostControlEndpoint)
	md.WorkloadAuthMode = WorkloadAuthMode(strings.TrimSpace(string(md.WorkloadAuthMode)))
	switch md.WorkloadAuthMode {
	case "", WorkloadAuthModeStatic, WorkloadAuthModeDPoP:
		return md, nil
	default:
		return InstanceMetadata{}, fmt.Errorf("unsupported workload_auth_mode %q", md.WorkloadAuthMode)
	}
}

// Dial discovers the vmhost guest control endpoint and returns a Client connected to it.
func Dial(ctx context.Context, opts ...grpc.DialOption) (*Client, error) {
	endpoint, err := DiscoverEndpoint(ctx)
	if err != nil {
		return nil, err
	}
	return DialEndpoint(ctx, endpoint, opts...)
}

// DialEndpoint connects to an explicit vmhost guest control gRPC endpoint.
func DialEndpoint(_ context.Context, endpoint string, opts ...grpc.DialOption) (*Client, error) {
	if strings.TrimSpace(endpoint) == "" {
		return nil, errors.New("host control endpoint is required")
	}
	dialOpts := append([]grpc.DialOption{
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	}, opts...)
	conn, err := grpc.NewClient(endpoint, dialOpts...)
	if err != nil {
		return nil, err
	}
	c := NewClient(conn)
	c.closer = conn.Close
	return c, nil
}

func NewClient(conn grpc.ClientConnInterface) *Client {
	return &Client{
		Keys:     workloadpb.NewInstanceKeysClient(conn),
		Identity: workloadpb.NewWorkloadIdentityClient(conn),
		now:      func() time.Time { return time.Now().UTC() },
	}
}

func (c *Client) Close() error {
	if c == nil || c.closer == nil {
		return nil
	}
	return c.closer()
}

func (c *Client) GetPublicKey(ctx context.Context, keyID string) (InstanceKey, error) {
	resp, err := c.Keys.GetPublicKey(ctx, &workloadpb.GetPublicKeyRequest{KeyId: keyID})
	if err != nil {
		return InstanceKey{}, err
	}
	return parseInstanceKeyResponse(resp)
}

func (c *Client) GetKeyCertificate(ctx context.Context, keyID string) (KeyCertificate, error) {
	resp, err := c.Keys.GetKeyCertificate(ctx, &workloadpb.GetKeyCertificateRequest{KeyId: keyID})
	if err != nil {
		return KeyCertificate{}, err
	}
	if resp.GetKey() == nil {
		return KeyCertificate{}, errors.New("host returned key certificate without key metadata")
	}
	key, err := parseInstanceKeyResponse(resp.GetKey())
	if err != nil {
		return KeyCertificate{}, err
	}
	if resp.GetCertificate() == "" || resp.GetIssuer() == "" {
		return KeyCertificate{}, errors.New("host returned incomplete instance key certificate")
	}
	return KeyCertificate{
		Key:         key,
		Certificate: resp.GetCertificate(),
		Issuer:      resp.GetIssuer(),
	}, nil
}

func (c *Client) Sign(ctx context.Context, keyID string, message []byte, sigContext string) ([]byte, error) {
	if keyID == "" || len(message) == 0 || len(message) > MaxSignMessageBytes {
		return nil, errors.New("key_id and a non-empty message up to 64 KiB are required")
	}
	if len(sigContext) > MaxSignContextBytes {
		return nil, errors.New("signing context must be at most 255 bytes")
	}
	if isReservedIssuerContext(sigContext) {
		return nil, fmt.Errorf("signature context %q is reserved for workload identity issuers", sigContext)
	}
	resp, err := c.Keys.Sign(ctx, &workloadpb.SignRequest{
		KeyId:   keyID,
		Message: message,
		Context: sigContext,
	})
	if err != nil {
		return nil, err
	}
	if len(resp.GetSignature()) != MLDSA44SignatureSize {
		return nil, fmt.Errorf("host returned invalid ML-DSA-44 signature length %d", len(resp.GetSignature()))
	}
	return resp.GetSignature(), nil
}

// SignValue produces an offline-verifiable SignedEnvelope embedding payload.
// It obtains the regional issuer via GetKeyCertificate so the signing key's
// certificate is guaranteed to be persisted before signing.
func (c *Client) SignValue(ctx context.Context, keyID string, payload []byte, sigContext string) (string, error) {
	return c.signEnvelope(ctx, keyID, payload, sigContext, true)
}

// SignDetached produces an offline-verifiable SignedEnvelope without embedding
// payload. It obtains the regional issuer via GetKeyCertificate so the signing
// key's certificate is guaranteed to be persisted before signing.
func (c *Client) SignDetached(ctx context.Context, keyID string, payload []byte, sigContext string) (string, error) {
	return c.signEnvelope(ctx, keyID, payload, sigContext, false)
}

func (c *Client) signEnvelope(ctx context.Context, keyID string, payload []byte, sigContext string, includePayload bool) (string, error) {
	if len(payload) == 0 {
		return "", errors.New("payload is required")
	}
	if isReservedProtocolContext(sigContext) {
		return "", fmt.Errorf("signature context %q is reserved for workload identity protocol envelopes", sigContext)
	}
	cert, err := c.GetKeyCertificate(ctx, keyID)
	if err != nil {
		return "", err
	}
	claims, err := ParseKeyCertClaims(cert.Certificate)
	if err != nil {
		return "", fmt.Errorf("parse instance key certificate: %w", err)
	}
	if claims.InstanceID == "" {
		return "", errors.New("instance key certificate is missing instance_id")
	}
	sig, err := c.Sign(ctx, cert.Key.KeyID, payload, sigContext)
	if err != nil {
		return "", err
	}
	env := SignedEnvelope{
		Version:    EnvelopeVersion,
		Algorithm:  AlgorithmMLDSA44,
		Issuer:     cert.Issuer,
		InstanceID: claims.InstanceID,
		KeyID:      cert.Key.KeyID,
		Context:    sigContext,
		Signature:  sig,
	}
	if includePayload {
		env.Payload = payload
	}
	envBytes, err := json.Marshal(env)
	if err != nil {
		return "", fmt.Errorf("marshal signed envelope: %w", err)
	}
	encoded := base64.RawURLEncoding.EncodeToString(envBytes)
	if len(encoded) > MaxSignedEnvelopeSize {
		return "", errors.New("signed envelope exceeds maximum size")
	}
	return encoded, nil
}

func (c *Client) FetchCredential(ctx context.Context, audience, keyID string) (IssuedCredential, error) {
	if audience == "" || len(audience) > MaxAudienceBytes || keyID == "" {
		return IssuedCredential{}, errors.New("audience and key_id are required")
	}
	resp, err := c.Identity.FetchCredential(ctx, &workloadpb.FetchCredentialRequest{
		Audience: audience,
		KeyId:    keyID,
	})
	if err != nil {
		return IssuedCredential{}, err
	}
	if resp.GetCredential() == "" || resp.GetExpiresAt() == nil {
		return IssuedCredential{}, errors.New("host returned an incomplete workload credential")
	}
	return IssuedCredential{
		Credential: resp.GetCredential(),
		ExpiresAt:  resp.GetExpiresAt().AsTime(),
	}, nil
}

// SignPoP signs a fresh RFC 9449 DPoP proof bound to grant and binding using
// the host-held ML-DSA-44 key identified by keyID.
func (c *Client) SignPoP(ctx context.Context, keyID, grant string, binding api.RequestAuthBinding) (string, error) {
	if keyID == "" || grant == "" || binding.Method == "" || binding.Target == "" {
		return "", errors.New("key_id, grant, method, and target are required for PoP")
	}
	jti, err := randomBase64URL(16)
	if err != nil {
		return "", fmt.Errorf("generate PoP jti: %w", err)
	}
	claims := PoPClaims{
		JTI:        jti,
		IssuedAt:   c.now().Unix(),
		Method:     binding.Method,
		Target:     binding.Target,
		TokenHash:  TokenHash(grant),
		BodySHA256: binding.BodySHA256,
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("marshal PoP claims: %w", err)
	}
	sig, err := c.Sign(ctx, keyID, payload, PoPSignatureContext)
	if err != nil {
		return "", err
	}
	envBytes, err := json.Marshal(PoPEnvelope{
		Version:   EnvelopeVersion,
		Algorithm: AlgorithmMLDSA44,
		KeyID:     keyID,
		Payload:   payload,
		Signature: sig,
	})
	if err != nil {
		return "", fmt.Errorf("marshal PoP envelope: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(envBytes), nil
}

func parseInstanceKeyResponse(resp *workloadpb.InstanceKey) (InstanceKey, error) {
	if resp.GetAlgorithm() != workloadpb.KeyAlgorithm_KEY_ALGORITHM_ML_DSA_44 {
		return InstanceKey{}, fmt.Errorf("unsupported host key algorithm %v", resp.GetAlgorithm())
	}
	if len(resp.GetPublicKey()) != MLDSA44PublicKeySize {
		return InstanceKey{}, fmt.Errorf("invalid host ML-DSA-44 public key size %d", len(resp.GetPublicKey()))
	}
	expectedKID := KeyID(resp.GetPublicKey())
	if resp.GetKeyId() == "" || resp.GetKeyId() != expectedKID {
		return InstanceKey{}, errors.New("host returned mismatched key_id")
	}
	var createdAt time.Time
	if resp.GetCreatedAt() != nil {
		createdAt = resp.GetCreatedAt().AsTime()
	}
	return InstanceKey{
		KeyID:     resp.GetKeyId(),
		Algorithm: AlgorithmMLDSA44,
		PublicKey: resp.GetPublicKey(),
		CreatedAt: createdAt,
	}, nil
}

type TransportSecurity int

const (
	TransportSecurityRequired TransportSecurity = iota
	TransportSecurityOptional
)

// TokenSource caches a short-lived ML-DSA-65 workload grant for an audience and
// implements both api.TokenSource and api.RequestAuthenticator for RFC 9449 DPoP.
type TokenSource struct {
	client   *Client
	audience string

	mu         sync.Mutex
	key        InstanceKey
	credential string
	expiresAt  time.Time
}

var (
	_ api.TokenSource          = (*TokenSource)(nil)
	_ api.RequestAuthenticator = (*TokenSource)(nil)
)

func (c *Client) TokenSource(audience string) *TokenSource {
	return &TokenSource{
		client:   c,
		audience: audience,
	}
}

func (c *Client) PerRPCCredentials(audience string, security TransportSecurity) credentials.PerRPCCredentials {
	return c.TokenSource(audience).PerRPCCredentials(security)
}

func (ts *TokenSource) PerRPCCredentials(security TransportSecurity) credentials.PerRPCCredentials {
	return &popPerRPCCredentials{
		source:   ts,
		security: security,
	}
}

func (ts *TokenSource) IssueToken(ctx context.Context, minDuration time.Duration, force bool) (string, error) {
	_, cred, err := ts.ensureCredential(ctx, minDuration, force)
	return cred, err
}

func (ts *TokenSource) AuthenticateRequest(ctx context.Context, minDuration time.Duration, force bool, binding api.RequestAuthBinding) (api.RequestAuthHeaders, error) {
	key, cred, err := ts.ensureCredential(ctx, minDuration, force)
	if err != nil {
		return api.RequestAuthHeaders{}, err
	}

	pop, err := ts.client.SignPoP(ctx, key.KeyID, cred, binding)
	if err != nil && isNotFound(err) {
		// Host key disappeared (for example after a vmhost restart); re-discover the key and mint a matching grant once.
		ts.invalidateKey(key.KeyID)
		key, cred, err = ts.ensureCredential(ctx, minDuration, true)
		if err != nil {
			return api.RequestAuthHeaders{}, err
		}
		pop, err = ts.client.SignPoP(ctx, key.KeyID, cred, binding)
	}
	if err != nil {
		return api.RequestAuthHeaders{}, err
	}

	return api.RequestAuthHeaders{
		Authorization: AuthScheme + " " + cred,
		DPoP:          pop,
	}, nil
}

func (ts *TokenSource) invalidateKey(staleKeyID string) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.key.KeyID == staleKeyID {
		ts.key = InstanceKey{}
		ts.credential = ""
		ts.expiresAt = time.Time{}
	}
}

func (ts *TokenSource) ensureCredential(ctx context.Context, _ time.Duration, force bool) (InstanceKey, string, error) {
	ts.mu.Lock()
	defer ts.mu.Unlock()

	if ts.key.KeyID == "" {
		key, err := ts.client.GetPublicKey(ctx, "")
		if err != nil {
			return InstanceKey{}, "", err
		}
		ts.key = key
	}

	now := ts.client.now()
	// Short-lived PQC grants (~5m) always refresh inside credentialRefreshMargin rather
	// than honoring legacy multi-minute minDuration hints, which would bypass caching on every RPC.
	if !force && ts.credential != "" && now.Add(credentialRefreshMargin).Before(ts.expiresAt) {
		return ts.key, ts.credential, nil
	}

	issued, err := ts.client.FetchCredential(ctx, ts.audience, ts.key.KeyID)
	if err != nil && isNotFound(err) {
		ts.key = InstanceKey{}
		ts.credential = ""
		ts.expiresAt = time.Time{}

		key, keyErr := ts.client.GetPublicKey(ctx, "")
		if keyErr != nil {
			return InstanceKey{}, "", keyErr
		}
		ts.key = key
		issued, err = ts.client.FetchCredential(ctx, ts.audience, ts.key.KeyID)
	}
	if err != nil {
		// Keep serving an unexpired cached grant across transient refresh failures unless force was requested.
		if !force && ts.credential != "" && now.Before(ts.expiresAt) {
			return ts.key, ts.credential, nil
		}
		return InstanceKey{}, "", err
	}

	ts.credential = issued.Credential
	ts.expiresAt = issued.ExpiresAt
	return ts.key, ts.credential, nil
}

type popPerRPCCredentials struct {
	source   *TokenSource
	security TransportSecurity
}

func (p *popPerRPCCredentials) RequireTransportSecurity() bool {
	return p.security == TransportSecurityRequired
}

func (p *popPerRPCCredentials) GetRequestMetadata(ctx context.Context, _ ...string) (map[string]string, error) {
	ri, ok := credentials.RequestInfoFromContext(ctx)
	if !ok || ri.Method == "" {
		return nil, errors.New("gRPC method unavailable for workload PoP binding")
	}
	hdrs, err := p.source.AuthenticateRequest(ctx, 0, false, api.RequestAuthBinding{
		Method: "GRPC",
		Target: ri.Method,
	})
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"authorization": hdrs.Authorization,
		PoPHeader:       hdrs.DPoP,
	}, nil
}

func isNotFound(err error) bool {
	var grpcStatus interface{ GRPCStatus() *status.Status }
	return errors.As(err, &grpcStatus) && grpcStatus.GRPCStatus().Code() == codes.NotFound
}
