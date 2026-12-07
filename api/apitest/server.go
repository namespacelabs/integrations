package apitest

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/test/bufconn"
	"namespacelabs.dev/go-ids"
	"namespacelabs.dev/integrations/api"
	"namespacelabs.dev/integrations/api/github"
	"namespacelabs.dev/integrations/api/network"
	"namespacelabs.dev/integrations/nsc/grpcapi"
	githubv1beta "namespacelabs.dev/integrations/proto/namespace/cloud/github/v1beta"
	networkv1beta "namespacelabs.dev/integrations/proto/namespace/cloud/network/v1beta"
)

// Config holds workspace-level settings that change how the fakes behave.
// DefaultConfig returns the values production uses for a typical workspace.
type Config struct {
	// TenantID is used when building custom runner image references.
	TenantID string
	// Registry is the registry host used in custom runner image references.
	Registry string

	// MinCacheVolumeSizeGB is the smallest cache volume a runner profile may request.
	MinCacheVolumeSizeGB int32
	// MaxVolumeSizeMB is the largest cache volume (size plus reserved size) allowed.
	MaxVolumeSizeMB int64
	// GranularShapes enables the extended set of Linux instance shapes.
	GranularShapes bool
	// MacOS16CPUShapes enables the 16-CPU macOS shapes.
	MacOS16CPUShapes bool
	// DisableDefaultProfiles stops ListProfiles from creating the workspace's
	// built-in "default" and "default-arm64" runner profiles.
	DisableDefaultProfiles bool

	// KnownRulesets lists the managed egress ruleset tags that egress
	// policies may reference in additional_rulesets. Production manages
	// this list centrally, so it is empty by default: set the tags your
	// tests use.
	KnownRulesets []string
	// MaxEgressPolicies is the maximum number of egress policies per workspace.
	MaxEgressPolicies int

	// EgressPolicyPropagationDelay simulates how long a new egress policy
	// takes to reach the cached workspace policy that instance creation
	// reads. Until then, creating or updating a runner profile that uses the
	// policy fails with InvalidArgument "egress policy tag ... does not
	// reference an existing policy", as it does in production. Zero
	// disables the simulation.
	EgressPolicyPropagationDelay time.Duration
}

// DefaultConfig returns a Config with production defaults.
func DefaultConfig() Config {
	return Config{
		TenantID:             "tenant-apitest",
		Registry:             "nscr.io",
		MinCacheVolumeSizeGB: 20,
		MaxVolumeSizeMB:      1024 * 1024,
		MaxEgressPolicies:    100,
	}
}

// Option configures a Server.
type Option func(*options)

type options struct {
	config        Config
	requiredToken string
	clock         func() time.Time
	newID         func() string
	imageBuilds   ImageBuildPolicy
}

// WithConfig replaces the workspace configuration.
func WithConfig(c Config) Option { return func(o *options) { o.config = c } }

// WithRequiredToken makes every RPC fail with Unauthenticated unless it
// carries "Authorization: Bearer <tok>".
func WithRequiredToken(tok string) Option { return func(o *options) { o.requiredToken = tok } }

// WithClock replaces the clock used for timestamps.
func WithClock(now func() time.Time) Option { return func(o *options) { o.clock = now } }

// WithIDGenerator replaces the generator of random ID suffixes (for example
// the part of a runner profile ID after "ghpf_"). Use it for deterministic tests.
func WithIDGenerator(newID func() string) Option { return func(o *options) { o.newID = newID } }

// WithImageBuilds sets how custom runner image builds complete.
func WithImageBuilds(p ImageBuildPolicy) Option { return func(o *options) { o.imageBuilds = p } }

// Server hosts the fakes on a single gRPC server.
type Server struct {
	Profiles       *ProfileService
	EgressPolicies *EgressPolicyService

	grpcServer *grpc.Server
	listener   net.Listener
	bufconn    *bufconn.Listener
	creds      credentials.TransportCredentials
	endpoint   string

	closeOnce sync.Once
}

const (
	bufconnEndpoint = "apitest.namespaceapis.local:443"
	certHostname    = "apitest.namespaceapis.local"
)

// NewServer starts a server that listens in memory. Connect to it with
// DialOptions, Conn, GitHubClient or NetworkClient.
func NewServer(opts ...Option) (*Server, error) {
	lis := bufconn.Listen(4 << 20)
	s, err := newServer(lis, bufconnEndpoint, opts)
	if err != nil {
		lis.Close()
		return nil, err
	}
	s.bufconn = lis
	return s, nil
}

// NewTLSServer starts a server on a random localhost TCP port. Use
// Endpoint and TransportCredentials (or DialOptions) to connect to it, for
// example from another process.
func NewTLSServer(opts ...Option) (*Server, error) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}

	s, err := newServer(lis, lis.Addr().String(), opts)
	if err != nil {
		lis.Close()
		return nil, err
	}
	return s, nil
}

func newServer(lis net.Listener, endpoint string, opts []Option) (*Server, error) {
	o := options{
		config:      DefaultConfig(),
		clock:       func() time.Time { return time.Now().UTC() },
		newID:       func() string { return ids.NewRandomBase32ID(8) },
		imageBuilds: ImageBuildsSucceed(1),
	}
	for _, opt := range opts {
		opt(&o)
	}

	serverCert, pool, err := selfSignedCert()
	if err != nil {
		return nil, err
	}

	ws := newWorkspace(o)

	s := &Server{
		Profiles:       &ProfileService{ws: ws},
		EgressPolicies: &EgressPolicyService{ws: ws},
		grpcServer: grpc.NewServer(
			grpc.Creds(credentials.NewServerTLSFromCert(&serverCert)),
			grpc.UnaryInterceptor(tokenInterceptor(o.requiredToken)),
		),
		listener: lis,
		creds:    credentials.NewTLS(&tls.Config{RootCAs: pool, ServerName: certHostname}),
		endpoint: endpoint,
	}

	githubv1beta.RegisterProfileServiceServer(s.grpcServer, s.Profiles)
	networkv1beta.RegisterEgressPolicyServiceServer(s.grpcServer, s.EgressPolicies)

	go func() { _ = s.grpcServer.Serve(lis) }()

	return s, nil
}

// Endpoint returns the address to connect to. For an in-memory server it is
// a placeholder that only works together with DialOptions.
func (s *Server) Endpoint() string { return s.endpoint }

// TransportCredentials returns client credentials that trust the server's
// self-signed certificate.
func (s *Server) TransportCredentials() credentials.TransportCredentials { return s.creds }

// DialOptions returns the options needed to reach the server. Pass them to
// any SDK client constructor (for example github.NewClientWithEndpoint)
// together with Endpoint.
func (s *Server) DialOptions() []grpc.DialOption {
	opts := []grpc.DialOption{grpc.WithTransportCredentials(s.creds)}
	if s.bufconn != nil {
		lis := s.bufconn
		opts = append(opts, grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		}))
	}
	return opts
}

// Conn opens a new client connection to the server. If token is non-empty,
// it is sent as a bearer token.
func (s *Server) Conn(ctx context.Context, token string) (*grpc.ClientConn, error) {
	var ts api.TokenSource
	if token != "" {
		ts = StaticToken(token)
	}
	return grpcapi.NewConnectionWithEndpoint(ctx, s.endpoint, ts, s.DialOptions()...)
}

// GitHubClient returns a GitHub API client (runner profiles) connected to the server.
func (s *Server) GitHubClient(ctx context.Context, opts ...ClientOption) (github.Client, error) {
	conn, err := s.Conn(ctx, clientToken(opts))
	if err != nil {
		return github.Client{}, err
	}
	return github.NewClientFromConn(conn), nil
}

// NetworkClient returns a network API client (egress policies) connected to the server.
func (s *Server) NetworkClient(ctx context.Context, opts ...ClientOption) (network.Client, error) {
	conn, err := s.Conn(ctx, clientToken(opts))
	if err != nil {
		return network.Client{}, err
	}
	return network.NewClientFromConn(conn), nil
}

// ClientOption configures clients returned by GitHubClient and NetworkClient.
type ClientOption func(*clientOptions)

type clientOptions struct {
	token string
}

// WithClientToken makes the client send tok as its bearer token.
func WithClientToken(tok string) ClientOption { return func(o *clientOptions) { o.token = tok } }

func clientToken(opts []ClientOption) string {
	var o clientOptions
	for _, opt := range opts {
		opt(&o)
	}
	return o.token
}

// Close stops the server and closes its listener.
func (s *Server) Close() {
	s.closeOnce.Do(func() {
		s.grpcServer.Stop()
		_ = s.listener.Close()
	})
}

func selfSignedCert() (tls.Certificate, *x509.CertPool, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}

	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	if err != nil {
		return tls.Certificate{}, nil, err
	}

	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: certHostname},
		DNSNames:              []string{certHostname, "localhost"},
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}

	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, nil, err
	}

	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, nil, err
	}

	pool := x509.NewCertPool()
	pool.AddCert(leaf)

	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, pool, nil
}

// workspace is the state shared by all fakes of a Server.
type workspace struct {
	mu sync.Mutex

	cfg         Config
	now         func() time.Time
	newID       func() string
	imageBuilds ImageBuildPolicy

	// knownRulesets is cfg.KnownRulesets, normalized.
	knownRulesets map[string]struct{}

	egress []*storedEgressPolicy // insertion order
	// egressDeletedAt records the latest deletion of each deleted egress
	// policy tag, like production's deletion log.
	egressDeletedAt map[string]time.Time
	profiles        []*storedProfile // creation order
}

func newWorkspace(o options) *workspace {
	known := make(map[string]struct{}, len(o.config.KnownRulesets))
	for _, tag := range o.config.KnownRulesets {
		known[normalizeRulesetTag(tag)] = struct{}{}
	}

	return &workspace{
		cfg:           o.config,
		now:           o.clock,
		newID:         o.newID,
		imageBuilds:   o.imageBuilds,
		knownRulesets: known,
	}
}

func normalizeRulesetTag(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}
