package apitest

import (
	"context"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"namespacelabs.dev/integrations/api"
)

// StaticToken returns an api.TokenSource that always issues tok.
func StaticToken(tok string) api.TokenSource {
	return staticToken(tok)
}

type staticToken string

func (t staticToken) IssueToken(context.Context, time.Duration, bool) (string, error) {
	return string(t), nil
}

func tokenInterceptor(required string) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if required != "" {
			md, _ := metadata.FromIncomingContext(ctx)
			var got string
			if v := md.Get("authorization"); len(v) > 0 {
				got = v[0]
			}

			bearer, ok := strings.CutPrefix(got, "Bearer ")
			if !ok || bearer != required {
				return nil, status.Error(codes.Unauthenticated, "invalid or missing bearer token")
			}
		}

		return handler(ctx, req)
	}
}
