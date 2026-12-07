package provider

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
	githubv1beta "namespacelabs.dev/integrations/proto/namespace/cloud/github/v1beta"
	networkv1beta "namespacelabs.dev/integrations/proto/namespace/cloud/network/v1beta"
)

// namespace_egress_policy data source.

type egressPolicyDataSource struct{ clients *clients }

type egressPolicyDataModel struct {
	Tag                  types.String   `tfsdk:"tag"`
	Description          types.String   `tfsdk:"description"`
	Mode                 types.String   `tfsdk:"mode"`
	DeepPacketInspection types.Bool     `tfsdk:"deep_packet_inspection"`
	AdditionalRulesets   []types.String `tfsdk:"additional_rulesets"`
	Revision             types.Int64    `tfsdk:"revision"`
}

func newEgressPolicyDataSource() datasource.DataSource { return &egressPolicyDataSource{} }

func (d *egressPolicyDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_egress_policy"
}

func (d *egressPolicyDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Looks up an existing workspace egress policy by tag. The policy's `rules` are not exposed. Use it to check that a policy exists, or to reference its `tag`.",
		Attributes: map[string]schema.Attribute{
			"tag":                    schema.StringAttribute{Required: true, MarkdownDescription: "Tag of the policy."},
			"description":            schema.StringAttribute{Computed: true},
			"mode":                   schema.StringAttribute{Computed: true, MarkdownDescription: "`disabled`, `allow_all`, `advisory` or `block`."},
			"deep_packet_inspection": schema.BoolAttribute{Computed: true, MarkdownDescription: "Whether HTTP and HTTPS interception is enabled."},
			"additional_rulesets":    schema.ListAttribute{ElementType: types.StringType, Computed: true, MarkdownDescription: "Tags of Namespace-managed rulesets appended after the policy's rules."},
			"revision":               schema.Int64Attribute{Computed: true, MarkdownDescription: "Server-side revision."},
		},
	}
}

func (d *egressPolicyDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, _ *datasource.ConfigureResponse) {
	if req.ProviderData != nil {
		d.clients = req.ProviderData.(*clients)
	}
}

func (d *egressPolicyDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var m egressPolicyDataModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}

	got, err := d.clients.egress.GetEgressPolicy(ctx, &networkv1beta.GetEgressPolicyRequest{Tag: m.Tag.ValueString()})
	if err != nil {
		resp.Diagnostics.AddError("Failed to read egress policy", apiError(err))
		return
	}

	p := got.GetPolicy()
	m.Description = types.StringValue(p.GetDescription())
	m.Mode = egressModes.FromProto(p.GetSpec().GetMode())
	m.DeepPacketInspection = types.BoolValue(p.GetSpec().GetDeepPacketInspection())
	m.AdditionalRulesets = stringsFrom(p.GetSpec().GetAdditionalRulesets(), []types.String{})
	m.Revision = types.Int64Value(got.GetRevision())

	resp.Diagnostics.Append(resp.State.Set(ctx, m)...)
}

// namespace_runner_profile data source.

type runnerProfileDataSource struct{ clients *clients }

type runnerProfileDataModel struct {
	ID              types.String `tfsdk:"id"`
	Tag             types.String `tfsdk:"tag"`
	Description     types.String `tfsdk:"description"`
	OS              types.String `tfsdk:"os"`
	MachineArch     types.String `tfsdk:"machine_arch"`
	VirtualCPU      types.Int64  `tfsdk:"virtual_cpu"`
	MemoryMegabytes types.Int64  `tfsdk:"memory_megabytes"`
	Version         types.Int64  `tfsdk:"version"`
	ImageRef        types.String `tfsdk:"image_ref"`
	ImageStatus     types.String `tfsdk:"image_status"`
}

func newRunnerProfileDataSource() datasource.DataSource { return &runnerProfileDataSource{} }

func (d *runnerProfileDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_runner_profile"
}

func (d *runnerProfileDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Looks up an existing runner profile by tag, including the built-in `default` and `default-arm64` profiles. Only a summary of the profile is exposed; caches, network policy and permissions are not.",
		Attributes: map[string]schema.Attribute{
			"tag":              schema.StringAttribute{Required: true, MarkdownDescription: "Profile tag, for example `default`. A `namespace-profile-` prefix is accepted and ignored."},
			"id":               schema.StringAttribute{Computed: true, MarkdownDescription: "Profile ID (`ghpf_...`)."},
			"description":      schema.StringAttribute{Computed: true},
			"os":               schema.StringAttribute{Computed: true, MarkdownDescription: "Runner OS image, for example `ubuntu-24.04`."},
			"machine_arch":     schema.StringAttribute{Computed: true, MarkdownDescription: "CPU architecture: `amd64` or `arm64`."},
			"virtual_cpu":      schema.Int64Attribute{Computed: true, MarkdownDescription: "Number of virtual CPUs."},
			"memory_megabytes": schema.Int64Attribute{Computed: true, MarkdownDescription: "Memory in megabytes."},
			"version":          schema.Int64Attribute{Computed: true, MarkdownDescription: "Server-side version. It increases on every update."},
			"image_ref":        schema.StringAttribute{Computed: true, MarkdownDescription: "Reference of the latest custom image build, if the profile has a custom image."},
			"image_status":     schema.StringAttribute{Computed: true, MarkdownDescription: "Status of the latest custom image build: `building`, `ready` or `failed`."},
		},
	}
}

func (d *runnerProfileDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, _ *datasource.ConfigureResponse) {
	if req.ProviderData != nil {
		d.clients = req.ProviderData.(*clients)
	}
}

func (d *runnerProfileDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var m runnerProfileDataModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}

	tag := strings.TrimPrefix(m.Tag.ValueString(), profileTagPrefix)
	p, err := findProfile(ctx, d.clients, func(p *githubv1beta.RunnerProfileWithStatus) bool { return p.GetSpec().GetTag() == tag })
	if err != nil {
		resp.Diagnostics.AddError("Failed to list runner profiles", apiError(err))
		return
	}
	if p == nil {
		resp.Diagnostics.AddError("Runner profile not found", fmt.Sprintf("No runner profile has tag %q.", tag))
		return
	}

	m.ID = types.StringValue(p.GetProfileId())
	m.Description = types.StringValue(p.GetSpec().GetDescription())
	m.OS = types.StringValue(p.GetSpec().GetOs())
	m.MachineArch = types.StringValue(p.GetSpec().GetInstanceShape().GetMachineArch())
	m.VirtualCPU = types.Int64Value(int64(p.GetSpec().GetInstanceShape().GetVirtualCpu()))
	m.MemoryMegabytes = types.Int64Value(int64(p.GetSpec().GetInstanceShape().GetMemoryMegabytes()))
	m.Version = types.Int64Value(p.GetVersion())
	m.ImageRef = types.StringNull()
	m.ImageStatus = types.StringNull()
	if latest := latestImage(p); latest != nil {
		m.ImageRef = types.StringValue(latest.GetImageStatus().GetImageRef())
		m.ImageStatus = imageStatuses.FromProto(latest.GetImageStatus().GetStatus())
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, m)...)
}
