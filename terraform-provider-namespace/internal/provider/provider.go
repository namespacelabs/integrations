// Package provider implements the Namespace Terraform provider.
package provider

import (
	"context"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"google.golang.org/grpc"
	"namespacelabs.dev/integrations/api"
	"namespacelabs.dev/integrations/api/github"
	"namespacelabs.dev/integrations/api/network"
	"namespacelabs.dev/integrations/auth"
	"namespacelabs.dev/integrations/nsc/apienv"
	githubv1beta "namespacelabs.dev/integrations/proto/namespace/cloud/github/v1beta"
	networkv1beta "namespacelabs.dev/integrations/proto/namespace/cloud/network/v1beta"
)

const defaultPollInterval = 10 * time.Second

// Option customizes the provider. Options exist for tests; they are not
// reachable from Terraform configuration.
type Option func(*NamespaceProvider)

// WithTokenSource makes the provider authenticate with ts instead of loading
// credentials from token_file or the environment.
func WithTokenSource(ts api.TokenSource) Option {
	return func(p *NamespaceProvider) { p.tokenSource = ts }
}

// WithEndpoint sets the default API endpoint. The endpoint attribute still overrides it.
func WithEndpoint(endpoint string) Option {
	return func(p *NamespaceProvider) { p.defaultEndpoint = endpoint }
}

// WithDialOptions appends gRPC dial options to every connection.
func WithDialOptions(opts ...grpc.DialOption) Option {
	return func(p *NamespaceProvider) { p.dialOpts = append(p.dialOpts, opts...) }
}

// WithPollInterval sets how often the provider polls while waiting for
// custom runner image builds.
func WithPollInterval(d time.Duration) Option {
	return func(p *NamespaceProvider) { p.pollInterval = d }
}

// NamespaceProvider is the Terraform provider for Namespace.
type NamespaceProvider struct {
	version string

	tokenSource     api.TokenSource
	defaultEndpoint string
	dialOpts        []grpc.DialOption
	pollInterval    time.Duration
}

var _ provider.Provider = &NamespaceProvider{}

// New returns a constructor for the provider.
func New(version string, opts ...Option) func() provider.Provider {
	return func() provider.Provider {
		p := &NamespaceProvider{version: version, pollInterval: defaultPollInterval}
		for _, opt := range opts {
			opt(p)
		}
		return p
	}
}

// clients is passed to resources and data sources.
type clients struct {
	profiles     githubv1beta.ProfileServiceClient
	egress       networkv1beta.EgressPolicyServiceClient
	pollInterval time.Duration
}

type providerModel struct {
	TokenFile types.String `tfsdk:"token_file"`
	Endpoint  types.String `tfsdk:"endpoint"`
}

func (p *NamespaceProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "namespace"
	resp.Version = p.version
}

func (p *NamespaceProvider) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages [Namespace](https://namespace.so) workspace resources, such as GitHub runner profiles and egress policies.\n\n" +
			"Credentials are loaded from `token_file` when set. Otherwise the provider uses `NSC_TOKEN_FILE`, " +
			"the workload token of a Namespace instance, or the credentials stored by `nsc login`, in that order.",
		Attributes: map[string]schema.Attribute{
			"token_file": schema.StringAttribute{
				MarkdownDescription: "Path to a Namespace token file (the same JSON format `nsc login` stores). The file is re-read on every request, so it can be refreshed while Terraform runs.",
				Optional:            true,
			},
			"endpoint": schema.StringAttribute{
				MarkdownDescription: "Namespace API endpoint. Defaults to `NSC_PUBLIC_GLOBAL_ENDPOINT`, or `https://global.namespaceapis.com`.",
				Optional:            true,
			},
		},
	}
}

func (p *NamespaceProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var cfg providerModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}

	ts := p.tokenSource
	if ts == nil {
		var err error
		if path := cfg.TokenFile.ValueString(); path != "" {
			ts, err = auth.LoadLocalToken(path)
		} else {
			ts, err = auth.LoadDefaults()
		}
		if err != nil {
			resp.Diagnostics.AddError("Failed to load Namespace credentials", err.Error())
			return
		}
	}

	endpoint := p.defaultEndpoint
	if endpoint == "" {
		endpoint = apienv.PublicGlobalEndpoint()
	}
	if v := cfg.Endpoint.ValueString(); v != "" {
		endpoint = v
	}

	gh, err := github.NewClientWithEndpoint(ctx, endpoint, ts, p.dialOpts...)
	if err != nil {
		resp.Diagnostics.AddError("Failed to create Namespace API client", err.Error())
		return
	}

	nw, err := network.NewClientWithEndpoint(ctx, endpoint, ts, p.dialOpts...)
	if err != nil {
		resp.Diagnostics.AddError("Failed to create Namespace API client", err.Error())
		return
	}

	c := &clients{profiles: gh.Profiles, egress: nw.EgressPolicies, pollInterval: p.pollInterval}
	resp.ResourceData = c
	resp.DataSourceData = c
}

func (p *NamespaceProvider) Resources(context.Context) []func() resource.Resource {
	return []func() resource.Resource{
		newEgressPolicyResource,
		newRunnerProfileResource,
	}
}

func (p *NamespaceProvider) DataSources(context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{
		newEgressPolicyDataSource,
		newRunnerProfileDataSource,
	}
}
