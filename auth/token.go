package auth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/durationpb"
	"namespacelabs.dev/integrations/api"
	"namespacelabs.dev/integrations/auth/workloadidentity"
	"namespacelabs.dev/integrations/nsc/apienv"
	"namespacelabs.dev/integrations/nsc/grpcapi"
	iamv1beta "namespacelabs.dev/integrations/proto/namespace/cloud/iam/v1beta"
	"namespacelabs.dev/integrations/proto/namespace/cloud/iam/v1beta/iamv1betaconnect"
	sessions "namespacelabs.dev/integrations/proto/namespace/private/sessions"
)

func TenantCertificateSource(tokenSource api.TokenSource) api.CertificateSource {
	return tenantCertificateSource{
		tokenSource: tokenSource,
		client: iamv1betaconnect.NewTenantServiceClient(
			http.DefaultClient,
			apienv.IAMEndpoint(),
		),
	}
}

type tenantCertificateSource struct {
	tokenSource api.TokenSource
	client      iamv1betaconnect.TenantServiceClient
}

func (ts tenantCertificateSource) IssueCertificate(ctx context.Context, minDuration time.Duration, force bool) (tls.Certificate, error) {
	privateKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}

	publicKeyDER, err := x509.MarshalPKIXPublicKey(&privateKey.PublicKey)
	if err != nil {
		return tls.Certificate{}, err
	}
	publicKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: publicKeyDER})

	req := connect.NewRequest(&iamv1beta.ExchangeTenantTokenForClientCertRequest{
		PublicKeyPem: string(publicKeyPEM),
	})

	// ConnectRPC endpoints verify DPoP through gRPC-style procedure bindings ("GRPC" + "/service/Method").
	hdrs, err := api.AuthenticateRequest(ctx, ts.tokenSource, minDuration, force, api.RequestAuthBinding{
		Method: "GRPC",
		Target: iamv1betaconnect.TenantServiceExchangeTenantTokenForClientCertProcedure,
	})
	if err != nil {
		return tls.Certificate{}, err
	}
	hdrs.ApplyToHTTPHeader(req.Header())

	resp, err := ts.client.ExchangeTenantTokenForClientCert(ctx, req)
	if err != nil {
		return tls.Certificate{}, err
	}
	if resp.Msg.GetClientCertificatePem() == "" {
		return tls.Certificate{}, fmt.Errorf("tenant client certificate response missing certificate")
	}

	privateKeyDER, err := x509.MarshalECPrivateKey(privateKey)
	if err != nil {
		return tls.Certificate{}, err
	}
	privateKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: privateKeyDER})

	return tls.X509KeyPair([]byte(resp.Msg.GetClientCertificatePem()), privateKeyPEM)
}

type loadedToken struct {
	BearerToken  string
	SessionToken string

	dir      string
	debugLog io.Writer

	mu             sync.Mutex
	sessionsClient sessions.UserSessionsServiceClient
}

func (t *loadedToken) client(ctx context.Context) (sessions.UserSessionsServiceClient, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.sessionsClient == nil {
		conn, err := grpcapi.NewConnectionWithEndpoint(ctx, apienv.IAMEndpoint(), nil)
		if err != nil {
			return nil, err
		}

		t.sessionsClient = sessions.NewUserSessionsServiceClient(conn)
	}

	return t.sessionsClient, nil
}

func (t *loadedToken) IssueToken(ctx context.Context, minDur time.Duration, skipCache bool) (string, error) {
	if t.SessionToken != "" {
		issue := func(dur time.Duration) (string, error) {
			cli, err := t.client(ctx)
			if err != nil {
				return "", err
			}

			res, err := cli.IssueTenantTokenFromSession(setGrpcBearer(ctx, t.SessionToken), &sessions.IssueTenantTokenFromSessionRequest{
				TokenDuration: durationpb.New(dur),
			})
			if err != nil {
				return "", err
			}

			return res.TenantToken, nil
		}

		if skipCache {
			return issue(minDur)
		}

		sessionClaims, err := ExtractClaims(t.SessionToken)
		if err != nil {
			return "", err
		}

		if t.dir != "" {
			cachePath := filepath.Join(t.dir, "token.cache")
			cacheContents, err := os.ReadFile(cachePath)
			if err != nil {
				if !os.IsNotExist(err) {
					return "", err
				}
			} else {
				cacheClaims, err := ExtractClaims(string(cacheContents))
				if err != nil {
					fmt.Fprintf(t.debugLog, "Ignoring invalid cached tenant token: %v\n", err)
				} else if cacheClaims.TenantID == sessionClaims.TenantID {
					if cacheClaims.VerifyExpiresAt(time.Now().Add(minDur), true) {
						return string(cacheContents), nil
					}
				}
			}
		}

		dur := 2 * minDur
		if dur > time.Hour {
			dur = time.Hour
		}

		newToken, err := issue(dur)
		if err == nil && t.dir != "" {
			cachePath := filepath.Join(t.dir, "token.cache")
			if err := writeFileAtomic(cachePath, []byte(newToken)); err != nil {
				fmt.Fprintf(t.debugLog, "Failed to write token cache: %v\n", err)
			}
		}

		return newToken, err
	}

	return t.BearerToken, nil
}

// writeFileAtomic replaces path in one step, so that concurrent readers never
// observe a partially written file. The file is only accessible by its owner.
func writeFileAtomic(path string, data []byte) (retErr error) {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	defer func() {
		if retErr != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}
	}()

	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

const defaultWorkloadTokenPath = "/var/run/nsc/token.json"

func LoadDefaults() (api.TokenSource, error) {
	tokenPath, metadataPath := resolveWorkloadPaths()
	t, err := loadWorkloadToken(tokenPath, metadataPath)
	if err == nil {
		return t, nil
	}

	if strings.TrimSpace(os.Getenv("NSC_TOKEN_FILE")) != "" || !os.IsNotExist(err) {
		return nil, err
	}

	return LoadUserToken()
}

func LoadUserToken() (api.TokenSource, error) {
	dir, err := configDir()
	if err != nil {
		return nil, err
	}

	token, err := loadFromFile(filepath.Join(dir, "token.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("you are not logged in to Namespace; try running `nsc login`")
		}
	}

	return token, err
}

func LoadWorkloadToken() (api.TokenSource, error) {
	tokenPath, metadataPath := resolveWorkloadPaths()
	return loadWorkloadToken(tokenPath, metadataPath)
}

func resolveWorkloadPaths() (tokenPath, metadataPath string) {
	envToken := strings.TrimSpace(os.Getenv("NSC_TOKEN_FILE"))
	envMetadata := strings.TrimSpace(os.Getenv(workloadidentity.MetadataFileEnvVar))

	tokenPath = defaultWorkloadTokenPath
	if envToken != "" {
		tokenPath = envToken
	}

	switch {
	case envMetadata != "":
		metadataPath = envMetadata
	case envToken != "":
		metadataPath = filepath.Join(filepath.Dir(envToken), "metadata.json")
	default:
		metadataPath = workloadidentity.DefaultMetadataPath
	}

	return tokenPath, metadataPath
}

func loadWorkloadToken(tokenPath, metadataPath string) (api.TokenSource, error) {
	md, err := workloadidentity.ReadMetadataFile(metadataPath)
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("read instance metadata %s: %w", metadataPath, err)
	}

	mode := md.WorkloadAuthMode
	if mode == "" {
		mode = workloadidentity.WorkloadAuthModeStatic
	}

	switch mode {
	case workloadidentity.WorkloadAuthModeStatic:
		return loadFromFile(tokenPath)
	case workloadidentity.WorkloadAuthModeDPoP:
		endpoint := strings.TrimSpace(os.Getenv(workloadidentity.EndpointEnvVar))
		if endpoint == "" {
			endpoint = md.HostControlEndpoint
		}
		if endpoint == "" {
			endpoint, err = workloadidentity.DiscoverEndpointWithOptions(context.Background(), workloadidentity.DiscoverOptions{
				MetadataPath: metadataPath,
			})
			if err != nil {
				return nil, fmt.Errorf("discover workload identity endpoint: %w", err)
			}
		}

		client, err := workloadidentity.DialEndpoint(context.Background(), endpoint)
		if err != nil {
			return nil, fmt.Errorf("dial workload identity endpoint %s: %w", endpoint, err)
		}
		return client.TokenSource(workloadidentity.DefaultAudience), nil
	default:
		return nil, fmt.Errorf("unsupported workload_auth_mode %q", mode)
	}
}

// LoadLocalToken returns a TokenSource that reloads the token from the
// specified file path on each IssueToken call, allowing the token to be
// updated without restarting the process.
func LoadLocalToken(path string) (api.TokenSource, error) {
	return reloadingToken{path: path}, nil
}

type reloadingToken struct {
	path string
}

func (r reloadingToken) IssueToken(ctx context.Context, minDuration time.Duration, force bool) (string, error) {
	tok, err := loadFromFile(r.path)
	if err != nil {
		return "", err
	}

	return tok.IssueToken(ctx, minDuration, force)
}

func loadFromFile(tokenFile string) (api.TokenSource, error) {
	contents, err := os.ReadFile(tokenFile)
	if err != nil {
		return nil, err
	}

	var tj struct {
		BearerToken  string `json:"bearer_token"`
		SessionToken string `json:"session_token"`
	}

	if err := json.Unmarshal(contents, &tj); err != nil {
		return nil, fmt.Errorf("failed to parse token file: %w", err)
	}

	return &loadedToken{
		BearerToken:  tj.BearerToken,
		SessionToken: tj.SessionToken,
		dir:          filepath.Dir(tokenFile),
		debugLog:     io.Discard,
	}, nil
}

func configDir() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return dir, err
	}

	return filepath.Join(dir, "ns"), nil
}

func setGrpcBearer(ctx context.Context, bearer string) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "authorization", fmt.Sprintf("Bearer %s", bearer))
}
