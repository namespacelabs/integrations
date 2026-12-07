package apitest

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	networkv1beta "namespacelabs.dev/integrations/proto/namespace/cloud/network/v1beta"
	"namespacelabs.dev/integrations/proto/namespace/stdlib"
)

func newTestServer(t *testing.T, opts ...Option) *Server {
	t.Helper()
	srv, err := NewServer(opts...)
	require.NoError(t, err)
	t.Cleanup(srv.Close)
	return srv
}

func networkClient(t *testing.T, srv *Server) networkv1beta.EgressPolicyServiceClient {
	t.Helper()
	cli, err := srv.NetworkClient(context.Background())
	require.NoError(t, err)
	t.Cleanup(func() { _ = cli.Close() })
	return cli.EgressPolicies
}

func requireStatus(t *testing.T, err error, code codes.Code, msgContains string) {
	t.Helper()
	require.Error(t, err)
	st, ok := status.FromError(err)
	require.True(t, ok, "not a status error: %v", err)
	assert.Equal(t, code, st.Code(), "message: %s", st.Message())
	assert.Contains(t, st.Message(), msgContains)
}

func allowPolicy(tag string, domains ...string) *networkv1beta.EgressPolicy {
	return &networkv1beta.EgressPolicy{
		Tag: tag,
		Spec: &networkv1beta.EgressPolicySpec{
			Mode: networkv1beta.EgressPolicySpec_BLOCK,
			Rules: []*networkv1beta.EgressPolicySpec_Rule{{
				Op:      networkv1beta.EgressPolicySpec_Rule_ALLOW,
				Matcher: &networkv1beta.EgressPolicySpec_Matcher{MatchDomains: domains},
			}},
		},
	}
}

func TestEgressPolicyLifecycle(t *testing.T) {
	ctx := context.Background()
	cli := networkClient(t, newTestServer(t))

	created, err := cli.CreateEgressPolicy(ctx, &networkv1beta.CreateEgressPolicyRequest{Policy: allowPolicy("ci", "github.com")})
	require.NoError(t, err)
	assert.EqualValues(t, 1, created.GetRevision())

	_, err = cli.CreateEgressPolicy(ctx, &networkv1beta.CreateEgressPolicyRequest{Policy: allowPolicy("ci", "github.com")})
	requireStatus(t, err, codes.AlreadyExists, `egress policy "ci" already exists`)

	_, err = cli.CreateEgressPolicy(ctx, &networkv1beta.CreateEgressPolicyRequest{Policy: allowPolicy("other", "example.com")})
	require.NoError(t, err)

	updated := allowPolicy("ci", "github.com", "*.githubusercontent.com")
	_, err = cli.UpdateEgressPolicy(ctx, &networkv1beta.UpdateEgressPolicyRequest{Policy: updated})
	requireStatus(t, err, codes.InvalidArgument, "policy revision must be positive")

	_, err = cli.UpdateEgressPolicy(ctx, &networkv1beta.UpdateEgressPolicyRequest{Policy: updated, MatchRevision: 7})
	requireStatus(t, err, codes.FailedPrecondition, "update does not match stored egress policy revision")

	upd, err := cli.UpdateEgressPolicy(ctx, &networkv1beta.UpdateEgressPolicyRequest{Policy: updated, MatchRevision: 1})
	require.NoError(t, err)
	assert.EqualValues(t, 2, upd.GetRevision())

	_, err = cli.UpdateEgressPolicy(ctx, &networkv1beta.UpdateEgressPolicyRequest{Policy: allowPolicy("missing", "a.com"), MatchRevision: 1})
	requireStatus(t, err, codes.NotFound, `egress policy "missing" not found`)

	got, err := cli.GetEgressPolicy(ctx, &networkv1beta.GetEgressPolicyRequest{Tag: "ci"})
	require.NoError(t, err)
	assert.EqualValues(t, 2, got.GetRevision())
	assert.True(t, proto.Equal(updated, got.GetPolicy()), "got %v", got.GetPolicy())

	_, err = cli.GetEgressPolicy(ctx, &networkv1beta.GetEgressPolicyRequest{Tag: "nope"})
	requireStatus(t, err, codes.NotFound, `egress policy "nope" not found`)

	// Updates keep insertion order.
	list, err := cli.ListEgressPolicies(ctx, &networkv1beta.ListEgressPoliciesRequest{})
	require.NoError(t, err)
	require.Len(t, list.GetPolicies(), 2)
	assert.Equal(t, "ci", list.GetPolicies()[0].GetPolicy().GetTag())
	assert.Equal(t, "other", list.GetPolicies()[1].GetPolicy().GetTag())
}

func TestEgressPolicyDelete(t *testing.T) {
	ctx := context.Background()
	clock, _ := fixedClock()
	srv := newTestServer(t, clock)
	cli := networkClient(t, srv)

	_, err := cli.CreateEgressPolicy(ctx, &networkv1beta.CreateEgressPolicyRequest{Policy: allowPolicy("ci", "github.com")})
	require.NoError(t, err)
	_, err = cli.UpdateEgressPolicy(ctx, &networkv1beta.UpdateEgressPolicyRequest{Policy: allowPolicy("ci", "example.com"), MatchRevision: 1})
	require.NoError(t, err)

	_, err = cli.DeleteEgressPolicy(ctx, &networkv1beta.DeleteEgressPolicyRequest{})
	requireStatus(t, err, codes.InvalidArgument, "tag is required")

	_, err = cli.DeleteEgressPolicy(ctx, &networkv1beta.DeleteEgressPolicyRequest{Tag: "ci", MatchRevision: proto.Int64(0)})
	requireStatus(t, err, codes.InvalidArgument, "policy revision must be positive")

	_, err = cli.DeleteEgressPolicy(ctx, &networkv1beta.DeleteEgressPolicyRequest{Tag: "missing"})
	requireStatus(t, err, codes.NotFound, `egress policy "missing" not found`)

	_, err = cli.DeleteEgressPolicy(ctx, &networkv1beta.DeleteEgressPolicyRequest{Tag: "ci", MatchRevision: proto.Int64(1)})
	requireStatus(t, err, codes.FailedPrecondition, "delete does not match stored egress policy revision")

	_, err = cli.DeleteEgressPolicy(ctx, &networkv1beta.DeleteEgressPolicyRequest{Tag: "ci", MatchRevision: proto.Int64(2)})
	require.NoError(t, err)

	list, err := cli.ListEgressPolicies(ctx, &networkv1beta.ListEgressPoliciesRequest{})
	require.NoError(t, err)
	assert.Empty(t, list.GetPolicies())

	const deleted = `egress policy "ci" was deleted at 2026-01-02T03:04:05Z`
	_, err = cli.GetEgressPolicy(ctx, &networkv1beta.GetEgressPolicyRequest{Tag: "ci"})
	requireStatus(t, err, codes.NotFound, deleted)
	_, err = cli.UpdateEgressPolicy(ctx, &networkv1beta.UpdateEgressPolicyRequest{Policy: allowPolicy("ci", "github.com"), MatchRevision: 2})
	requireStatus(t, err, codes.NotFound, deleted)
	_, err = cli.DeleteEgressPolicy(ctx, &networkv1beta.DeleteEgressPolicyRequest{Tag: "ci"})
	requireStatus(t, err, codes.NotFound, deleted)

	// The tag can be reused, starting over at revision 1.
	created, err := cli.CreateEgressPolicy(ctx, &networkv1beta.CreateEgressPolicyRequest{Policy: allowPolicy("ci", "github.com")})
	require.NoError(t, err)
	assert.EqualValues(t, 1, created.GetRevision())

	// Without match_revision, deletion is unconditional.
	_, err = cli.DeleteEgressPolicy(ctx, &networkv1beta.DeleteEgressPolicyRequest{Tag: "ci"})
	require.NoError(t, err)
	_, _, ok := srv.EgressPolicies.Get("ci")
	assert.False(t, ok)
}

func TestEgressPolicyHeaderValueRoundTrip(t *testing.T) {
	ctx := context.Background()
	cli := networkClient(t, newTestServer(t))

	p := &networkv1beta.EgressPolicy{
		Tag: "inject",
		Spec: &networkv1beta.EgressPolicySpec{
			Mode:                 networkv1beta.EgressPolicySpec_ADVISORY,
			DeepPacketInspection: true,
			Rules: []*networkv1beta.EgressPolicySpec_Rule{{
				Op:      networkv1beta.EgressPolicySpec_Rule_INJECT,
				Matcher: &networkv1beta.EgressPolicySpec_Matcher{MatchDomains: []string{"api.example.com"}},
				Inject: &networkv1beta.EgressPolicySpec_InjectOpts{
					HeaderName: "Authorization",
					FromEndpoint: &networkv1beta.EgressPolicySpec_InjectOpts_FromEndpoint{
						Url:     "tokens.example.com/issue",
						Headers: []*stdlib.HttpHeader{{Name: "X-Key", Value: "static"}},
					},
					ResolutionPolicy: networkv1beta.EgressPolicySpec_InjectOpts_RESOLUTION_POLICY_WHEN_STALE,
				},
			}},
		},
	}

	_, err := cli.CreateEgressPolicy(ctx, &networkv1beta.CreateEgressPolicyRequest{Policy: p})
	require.NoError(t, err)

	got, err := cli.GetEgressPolicy(ctx, &networkv1beta.GetEgressPolicyRequest{Tag: "inject"})
	require.NoError(t, err)

	h := got.GetPolicy().GetSpec().GetRules()[0].GetInject().GetFromEndpoint().GetHeaders()[0]
	assert.Empty(t, h.GetValue())
	assert.Equal(t, "static", h.GetValueFrom().GetStatic())
	// The URL is stored as sent.
	assert.Equal(t, "tokens.example.com/issue", got.GetPolicy().GetSpec().GetRules()[0].GetInject().GetFromEndpoint().GetUrl())
}

func TestEgressPolicyValidation(t *testing.T) {
	ctx := context.Background()
	cli := networkClient(t, newTestServer(t, WithConfig(func() Config {
		c := DefaultConfig()
		c.KnownRulesets = []string{"github"}
		return c
	}())))

	rule := func(op networkv1beta.EgressPolicySpec_Rule_RuleOp, mut func(*networkv1beta.EgressPolicySpec_Rule)) *networkv1beta.EgressPolicySpec_Rule {
		r := &networkv1beta.EgressPolicySpec_Rule{Op: op, Matcher: &networkv1beta.EgressPolicySpec_Matcher{MatchDomains: []string{"example.com"}}}
		if mut != nil {
			mut(r)
		}
		return r
	}

	policy := func(mut func(*networkv1beta.EgressPolicy)) *networkv1beta.EgressPolicy {
		p := &networkv1beta.EgressPolicy{Tag: "p", Spec: &networkv1beta.EgressPolicySpec{Mode: networkv1beta.EgressPolicySpec_BLOCK, DeepPacketInspection: true}}
		mut(p)
		return p
	}

	inject := func(mut func(*networkv1beta.EgressPolicySpec_InjectOpts)) func(*networkv1beta.EgressPolicySpec_Rule) {
		return func(r *networkv1beta.EgressPolicySpec_Rule) {
			r.Inject = &networkv1beta.EgressPolicySpec_InjectOpts{HeaderName: "Authorization", Value: "x"}
			mut(r.Inject)
		}
	}

	for _, tc := range []struct {
		name string
		p    *networkv1beta.EgressPolicy
		msg  string
	}{
		{"nil policy", nil, "policy tag is required"},
		{"empty tag", policy(func(p *networkv1beta.EgressPolicy) { p.Tag = "  " }), "policy tag is required"},
		{"long tag", policy(func(p *networkv1beta.EgressPolicy) { p.Tag = strings.Repeat("a", 65) }), "policy tag is too long, max length allowed is 64"},
		{"bad tag", policy(func(p *networkv1beta.EgressPolicy) { p.Tag = "Bad_Tag" }), `policy tag "Bad_Tag" must match regex "^[a-z0-9-]+$"`},
		{"long description", policy(func(p *networkv1beta.EgressPolicy) { p.Description = strings.Repeat("a", 257) }), `policy "p": description is too long`},
		{"deprecated domains", policy(func(p *networkv1beta.EgressPolicy) { p.Spec.AllowedEgressDomains = []string{"a.com"} }), "allowed_egress_domains cannot be set"},
		{"unknown ruleset", policy(func(p *networkv1beta.EgressPolicy) { p.Spec.AdditionalRulesets = []string{"nope"} }), `policy "p": unknown managed ruleset tag "nope"`},
		{"mode unset", policy(func(p *networkv1beta.EgressPolicy) { p.Spec.Mode = 0 }), `policy "p": mode must be set`},
		{"no domains", policy(func(p *networkv1beta.EgressPolicy) {
			p.Spec.Rules = append(p.Spec.Rules, rule(networkv1beta.EgressPolicySpec_Rule_ALLOW, func(r *networkv1beta.EgressPolicySpec_Rule) { r.Matcher = nil }))
		}), `policy "p" rule #0: must match at least one domain`},
		{"bad domain", policy(func(p *networkv1beta.EgressPolicy) {
			p.Spec.Rules = append(p.Spec.Rules, rule(networkv1beta.EgressPolicySpec_Rule_ALLOW, func(r *networkv1beta.EgressPolicySpec_Rule) { r.Matcher.MatchDomains = []string{"a.*.com"} }))
		}), `policy "p" rule #0: invalid egress allowlist domain "a.*.com"`},
		{"op unset", policy(func(p *networkv1beta.EgressPolicy) { p.Spec.Rules = append(p.Spec.Rules, rule(0, nil)) }), `policy "p" rule #0: op must be set`},
		{"allow with proxy", policy(func(p *networkv1beta.EgressPolicy) {
			p.Spec.Rules = append(p.Spec.Rules, rule(networkv1beta.EgressPolicySpec_Rule_ALLOW, func(r *networkv1beta.EgressPolicySpec_Rule) {
				r.Proxy = &networkv1beta.EgressPolicySpec_ProxyOpts{ViaDomain: "proxy.example.com"}
			}))
		}), "ALLOW rule must not set proxy or inject options"},
		{"proxy without dpi", policy(func(p *networkv1beta.EgressPolicy) {
			p.Spec.DeepPacketInspection = false
			p.Spec.Rules = append(p.Spec.Rules, rule(networkv1beta.EgressPolicySpec_Rule_PROXY, func(r *networkv1beta.EgressPolicySpec_Rule) {
				r.Proxy = &networkv1beta.EgressPolicySpec_ProxyOpts{ViaDomain: "proxy.example.com"}
			}))
		}), "PROXY rule requires deep_packet_inspection to be enabled"},
		{"proxy without via", policy(func(p *networkv1beta.EgressPolicy) {
			p.Spec.Rules = append(p.Spec.Rules, rule(networkv1beta.EgressPolicySpec_Rule_PROXY, nil))
		}), "PROXY rule requires proxy.via_domain"},
		{"proxy bad port", policy(func(p *networkv1beta.EgressPolicy) {
			p.Spec.Rules = append(p.Spec.Rules, rule(networkv1beta.EgressPolicySpec_Rule_PROXY, func(r *networkv1beta.EgressPolicySpec_Rule) {
				r.Proxy = &networkv1beta.EgressPolicySpec_ProxyOpts{ViaDomain: "proxy.example.com:0"}
			}))
		}), `invalid proxy target "proxy.example.com:0": port must be between 1 and 65535`},
		{"proxy wildcard", policy(func(p *networkv1beta.EgressPolicy) {
			p.Spec.Rules = append(p.Spec.Rules, rule(networkv1beta.EgressPolicySpec_Rule_PROXY, func(r *networkv1beta.EgressPolicySpec_Rule) {
				r.Proxy = &networkv1beta.EgressPolicySpec_ProxyOpts{ViaDomain: "*.example.com"}
			}))
		}), "wildcards are not supported"},
		{"inject two sources", policy(func(p *networkv1beta.EgressPolicy) {
			p.Spec.Rules = append(p.Spec.Rules, rule(networkv1beta.EgressPolicySpec_Rule_INJECT, inject(func(i *networkv1beta.EgressPolicySpec_InjectOpts) { i.FromSecretId = "sec_abc" })))
		}), "exactly one of inject.from_secret_id, inject.value or inject.from_endpoint is required"},
		{"inject bad secret", policy(func(p *networkv1beta.EgressPolicy) {
			p.Spec.Rules = append(p.Spec.Rules, rule(networkv1beta.EgressPolicySpec_Rule_INJECT, inject(func(i *networkv1beta.EgressPolicySpec_InjectOpts) { i.Value = ""; i.FromSecretId = "abc" })))
		}), "inject.from_secret_id is invalid"},
		{"inject bad header", policy(func(p *networkv1beta.EgressPolicy) {
			p.Spec.Rules = append(p.Spec.Rules, rule(networkv1beta.EgressPolicySpec_Rule_INJECT, inject(func(i *networkv1beta.EgressPolicySpec_InjectOpts) { i.HeaderName = "Bad Header" })))
		}), "inject.header_name is invalid"},
		{"inject once with value", policy(func(p *networkv1beta.EgressPolicy) {
			p.Spec.Rules = append(p.Spec.Rules, rule(networkv1beta.EgressPolicySpec_Rule_INJECT, inject(func(i *networkv1beta.EgressPolicySpec_InjectOpts) {
				i.ResolutionPolicy = networkv1beta.EgressPolicySpec_InjectOpts_RESOLUTION_POLICY_ONCE
			})))
		}), "inject.resolution_policy requires from_secret_id or from_endpoint"},
		{"inject when stale without endpoint", policy(func(p *networkv1beta.EgressPolicy) {
			p.Spec.Rules = append(p.Spec.Rules, rule(networkv1beta.EgressPolicySpec_Rule_INJECT, inject(func(i *networkv1beta.EgressPolicySpec_InjectOpts) {
				i.Value = ""
				i.FromSecretId = "sec_abc"
				i.ResolutionPolicy = networkv1beta.EgressPolicySpec_InjectOpts_RESOLUTION_POLICY_WHEN_STALE
			})))
		}), "inject.resolution_policy WHEN_STALE requires from_endpoint"},
		{"endpoint private ip", policy(func(p *networkv1beta.EgressPolicy) {
			p.Spec.Rules = append(p.Spec.Rules, rule(networkv1beta.EgressPolicySpec_Rule_INJECT, inject(func(i *networkv1beta.EgressPolicySpec_InjectOpts) {
				i.Value = ""
				i.FromEndpoint = &networkv1beta.EgressPolicySpec_InjectOpts_FromEndpoint{Url: "http://10.0.0.1/token"}
			})))
		}), "inject.from_endpoint.url is invalid"},
		{"endpoint header both", policy(func(p *networkv1beta.EgressPolicy) {
			p.Spec.Rules = append(p.Spec.Rules, rule(networkv1beta.EgressPolicySpec_Rule_INJECT, inject(func(i *networkv1beta.EgressPolicySpec_InjectOpts) {
				i.Value = ""
				i.FromEndpoint = &networkv1beta.EgressPolicySpec_InjectOpts_FromEndpoint{Url: "https://a.com", Headers: []*stdlib.HttpHeader{{Name: "X", Value: "v", ValueFrom: &stdlib.ResolvableValue{Static: "v"}}}}
			})))
		}), `egress policy rule #0: inject.from_endpoint: header "X" sets both value and value_from`},
		{"endpoint header empty", policy(func(p *networkv1beta.EgressPolicy) {
			p.Spec.Rules = append(p.Spec.Rules, rule(networkv1beta.EgressPolicySpec_Rule_INJECT, inject(func(i *networkv1beta.EgressPolicySpec_InjectOpts) {
				i.Value = ""
				i.FromEndpoint = &networkv1beta.EgressPolicySpec_InjectOpts_FromEndpoint{Url: "https://a.com", Headers: []*stdlib.HttpHeader{{Name: "X"}}}
			})))
		}), "inject.from_endpoint header #0 requires exactly one of static or from_secret_id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := cli.CreateEgressPolicy(ctx, &networkv1beta.CreateEgressPolicyRequest{Policy: tc.p})
			requireStatus(t, err, codes.InvalidArgument, tc.msg)
		})
	}

	// Ruleset tags are matched ignoring case and surrounding spaces, and stored as sent.
	p := allowPolicy("rulesets", "example.com")
	p.Spec.AdditionalRulesets = []string{" GitHub "}
	_, err := cli.CreateEgressPolicy(ctx, &networkv1beta.CreateEgressPolicyRequest{Policy: p})
	require.NoError(t, err)
	got, err := cli.GetEgressPolicy(ctx, &networkv1beta.GetEgressPolicyRequest{Tag: "rulesets"})
	require.NoError(t, err)
	assert.Equal(t, []string{" GitHub "}, got.GetPolicy().GetSpec().GetAdditionalRulesets())
}

func TestEgressPolicyLimit(t *testing.T) {
	ctx := context.Background()
	cfg := DefaultConfig()
	cfg.MaxEgressPolicies = 1
	cli := networkClient(t, newTestServer(t, WithConfig(cfg)))

	_, err := cli.CreateEgressPolicy(ctx, &networkv1beta.CreateEgressPolicyRequest{Policy: allowPolicy("a", "a.com")})
	require.NoError(t, err)
	_, err = cli.CreateEgressPolicy(ctx, &networkv1beta.CreateEgressPolicyRequest{Policy: allowPolicy("b", "b.com")})
	requireStatus(t, err, codes.ResourceExhausted, "want: 2 limit: 1")
}
