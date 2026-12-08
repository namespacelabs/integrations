// Package apitest provides in-memory fakes of Namespace APIs for tests.
//
// The fakes copy the observable behaviour of the production services as
// closely as practical: the same validation rules, gRPC status codes and
// error messages, server-side defaults and normalization, and
// version/revision semantics. Code that works against the fakes should behave
// the same way against Namespace.
//
// Currently supported services:
//
//   - namespace.cloud.github.v1beta.ProfileService (runner profiles)
//   - namespace.cloud.network.v1beta.EgressPolicyService (workspace egress policies)
//
// A Server hosts every fake on a single gRPC server. Both fakes share one
// workspace state, so cross-service references (a runner profile that uses
// an egress policy by tag) are checked the way production checks them.
// Like production, deleting an egress policy is a soft delete: references
// are not checked, and later lookups or references of the tag report when it
// was deleted.
//
// Usage:
//
//	srv, err := apitest.NewServer()
//	if err != nil { ... }
//	defer srv.Close()
//
//	profiles, err := srv.GitHubClient(ctx)
//	if err != nil { ... }
//	defer profiles.Close()
//
//	resp, err := profiles.Profiles.CreateProfile(ctx, &githubv1beta.CreateProfileRequest{...})
//
// The server always speaks TLS, using a self-signed certificate that clients
// obtained from DialOptions trust. That way the standard SDK clients, which
// require transport security to send bearer tokens, work against it unchanged.
// NewServer serves over an in-memory listener. NewTLSServer listens on a
// localhost TCP port, for callers in another process, such as a Terraform
// provider binary.
//
// What is not modeled:
//
//   - Per-RPC IAM permission checks. Only an optional bearer token check is
//     made (see WithRequiredToken).
//   - Write rate limits and audit events.
//   - Real image builds. A custom runner image's build outcome is set by
//     ImageBuildPolicy.
//   - Experiments and feature flags, apart from the ones exposed in Config.
package apitest
