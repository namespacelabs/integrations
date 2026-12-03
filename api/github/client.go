// Package github provides clients for Namespace's GitHub integration APIs,
// such as runner profile management.
package github

import (
	"context"

	"google.golang.org/grpc"
	"namespacelabs.dev/integrations/api"
	"namespacelabs.dev/integrations/nsc/apienv"
	"namespacelabs.dev/integrations/nsc/grpcapi"
	githubv1beta "namespacelabs.dev/integrations/proto/namespace/cloud/github/v1beta"
)

type Client struct {
	Profiles githubv1beta.ProfileServiceClient

	Conn *grpc.ClientConn
}

func NewClient(ctx context.Context, token api.TokenSource, opts ...grpc.DialOption) (Client, error) {
	return NewClientWithEndpoint(ctx, apienv.PublicGlobalEndpoint(), token, opts...)
}

func NewClientWithEndpoint(ctx context.Context, endpoint string, token api.TokenSource, opts ...grpc.DialOption) (Client, error) {
	conn, err := grpcapi.NewConnectionWithEndpoint(ctx, endpoint, token, opts...)
	if err != nil {
		return Client{}, err
	}

	return NewClientFromConn(conn), nil
}

// NewClientFromConn wraps an existing connection. Closing the client closes conn.
func NewClientFromConn(conn *grpc.ClientConn) Client {
	return Client{
		Profiles: githubv1beta.NewProfileServiceClient(conn),
		Conn:     conn,
	}
}

func (c Client) Close() error {
	if c.Conn == nil {
		return nil
	}
	return c.Conn.Close()
}
