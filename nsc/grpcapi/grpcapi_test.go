package grpcapi

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"namespacelabs.dev/integrations/api"
)

type staticBearerSource string

func (s staticBearerSource) IssueToken(context.Context, time.Duration, bool) (string, error) {
	return string(s), nil
}

type dpopTestSource struct {
	grant string
}

func (s dpopTestSource) IssueToken(context.Context, time.Duration, bool) (string, error) {
	return s.grant, nil
}

func (s dpopTestSource) AuthenticateRequest(_ context.Context, _ time.Duration, _ bool, binding api.RequestAuthBinding) (api.RequestAuthHeaders, error) {
	return api.RequestAuthHeaders{
		Authorization: "DPoP " + s.grant,
		DPoP:          "proof|" + binding.Method + "|" + binding.Target,
	}, nil
}

type noopProtoMsg struct{}

func (*noopProtoMsg) Marshal() ([]byte, error) { return nil, nil }
func (*noopProtoMsg) Unmarshal([]byte) error   { return nil }
func (*noopProtoMsg) Reset()                   {}
func (*noopProtoMsg) String() string           { return "" }
func (*noopProtoMsg) ProtoMessage()            {}

func TestConnectionSupportsBearerAndDPoPTokenSources(t *testing.T) {
	prev := RequireTransportSecurity
	RequireTransportSecurity = false
	t.Cleanup(func() { RequireTransportSecurity = prev })

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if !assert.NoError(t, err) {
		return
	}
	var lastAuth, lastDPoP string
	srv := grpc.NewServer(grpc.UnknownServiceHandler(func(_ any, stream grpc.ServerStream) error {
		md, _ := metadata.FromIncomingContext(stream.Context())
		lastAuth = ""
		lastDPoP = ""
		if v := md.Get("authorization"); len(v) > 0 {
			lastAuth = v[0]
		}
		if v := md.Get("dpop"); len(v) > 0 {
			lastDPoP = v[0]
		}
		var req noopProtoMsg
		_ = stream.RecvMsg(&req)
		return stream.SendMsg(&noopProtoMsg{})
	}))
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	t.Run("legacy bearer token source", func(t *testing.T) {
		conn, err := NewConnectionWithEndpointWithTransportCredentials(
			context.Background(),
			lis.Addr().String(),
			staticBearerSource("nsct_123"),
			insecure.NewCredentials(),
		)
		if !assert.NoError(t, err) {
			return
		}
		defer conn.Close()

		var resp noopProtoMsg
		assert.NoError(t, conn.Invoke(context.Background(), "/namespace.cloud.test.Svc/Ping", &noopProtoMsg{}, &resp))
		assert.Equal(t, "Bearer nsct_123", lastAuth)
		assert.Empty(t, lastDPoP)
	})

	t.Run("dpop request authenticator", func(t *testing.T) {
		conn, err := NewConnectionWithEndpointWithTransportCredentials(
			context.Background(),
			lis.Addr().String(),
			dpopTestSource{grant: "nscy_abc"},
			insecure.NewCredentials(),
		)
		if !assert.NoError(t, err) {
			return
		}
		defer conn.Close()

		var resp noopProtoMsg
		assert.NoError(t, conn.Invoke(context.Background(), "/namespace.cloud.test.Svc/Ping", &noopProtoMsg{}, &resp))
		assert.Equal(t, "DPoP nscy_abc", lastAuth)
		assert.Equal(t, "proof|GRPC|/namespace.cloud.test.Svc/Ping", lastDPoP)
	})
}
