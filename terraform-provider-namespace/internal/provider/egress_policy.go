package provider

import (
	"context"
	"fmt"
	"regexp"

	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	networkv1beta "namespacelabs.dev/integrations/proto/namespace/cloud/network/v1beta"
	"namespacelabs.dev/integrations/proto/namespace/stdlib"
)

var (
	egressModes = newEnumMap(map[string]networkv1beta.EgressPolicySpec_Mode{
		"disabled":  networkv1beta.EgressPolicySpec_DISABLED,
		"allow_all": networkv1beta.EgressPolicySpec_ALLOW_ALL,
		"advisory":  networkv1beta.EgressPolicySpec_ADVISORY,
		"block":     networkv1beta.EgressPolicySpec_BLOCK,
	})
	egressRuleOps = newEnumMap(map[string]networkv1beta.EgressPolicySpec_Rule_RuleOp{
		"allow":  networkv1beta.EgressPolicySpec_Rule_ALLOW,
		"proxy":  networkv1beta.EgressPolicySpec_Rule_PROXY,
		"inject": networkv1beta.EgressPolicySpec_Rule_INJECT,
	})
	resolutionPolicies = newEnumMap(map[string]networkv1beta.EgressPolicySpec_InjectOpts_ResolutionPolicy{
		"once":       networkv1beta.EgressPolicySpec_InjectOpts_RESOLUTION_POLICY_ONCE,
		"when_stale": networkv1beta.EgressPolicySpec_InjectOpts_RESOLUTION_POLICY_WHEN_STALE,
	})

	egressTagRegex = regexp.MustCompile(`^[a-z0-9-]+$`)
)

type egressPolicyModel struct {
	ID                   types.String      `tfsdk:"id"`
	Tag                  types.String      `tfsdk:"tag"`
	Description          types.String      `tfsdk:"description"`
	Mode                 types.String      `tfsdk:"mode"`
	DeepPacketInspection types.Bool        `tfsdk:"deep_packet_inspection"`
	AdditionalRulesets   []types.String    `tfsdk:"additional_rulesets"`
	Rules                []egressRuleModel `tfsdk:"rules"`
	Revision             types.Int64       `tfsdk:"revision"`
}

type egressRuleModel struct {
	Op           types.String       `tfsdk:"op"`
	MatchDomains []types.String     `tfsdk:"match_domains"`
	Proxy        *egressProxyModel  `tfsdk:"proxy"`
	Inject       *egressInjectModel `tfsdk:"inject"`
}

type egressProxyModel struct {
	ViaDomain types.String `tfsdk:"via_domain"`
}

type egressInjectModel struct {
	HeaderName       types.String         `tfsdk:"header_name"`
	Value            types.String         `tfsdk:"value"`
	FromSecretID     types.String         `tfsdk:"from_secret_id"`
	FromEndpoint     *egressEndpointModel `tfsdk:"from_endpoint"`
	ResolutionPolicy types.String         `tfsdk:"resolution_policy"`
}

type egressEndpointModel struct {
	URL     types.String        `tfsdk:"url"`
	Headers []egressHeaderModel `tfsdk:"headers"`
}

type egressHeaderModel struct {
	Name         types.String `tfsdk:"name"`
	Value        types.String `tfsdk:"value"`
	FromSecretID types.String `tfsdk:"from_secret_id"`
}

type egressPolicyResource struct {
	clients *clients
}

var (
	_ resource.ResourceWithConfigure      = &egressPolicyResource{}
	_ resource.ResourceWithImportState    = &egressPolicyResource{}
	_ resource.ResourceWithValidateConfig = &egressPolicyResource{}
)

func newEgressPolicyResource() resource.Resource { return &egressPolicyResource{} }

func (r *egressPolicyResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_egress_policy"
}

func (r *egressPolicyResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "A workspace egress policy. Runner profiles and other workloads apply it by tag.\n\n" +
			"~> **Note:** Deleting a policy does not check whether anything still references it. Runner profiles " +
			"that still use a deleted policy's tag fail to update until they point at an existing policy. Changing `tag` " +
			"deletes the policy and creates a new one, with the same effect on profiles that still use the old tag. By default the old policy " +
			"is deleted before profiles in the same configuration move to the new tag; set `lifecycle { create_before_destroy = true }` to avoid that gap.\n\n" +
			"Updates and deletes fail if the policy was changed outside Terraform since it was last read (see `revision`). " +
			"Run `terraform apply -refresh-only`, or plan again, to pick up the current version.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				MarkdownDescription: "Same as `tag`.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"tag": schema.StringAttribute{
				MarkdownDescription: "Workspace-unique tag that workloads use to reference the policy. Lowercase letters, digits and dashes, at most 64 characters. Changing it replaces the policy.",
				Required:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators: []validator.String{
					stringvalidator.LengthBetween(1, 64),
					stringvalidator.RegexMatches(egressTagRegex, "must contain only lowercase letters, digits and dashes"),
				},
			},
			"description": schema.StringAttribute{
				MarkdownDescription: "At most 256 characters.",
				Optional:            true,
				Validators:          []validator.String{stringvalidator.LengthAtMost(256)},
			},
			"mode": schema.StringAttribute{
				MarkdownDescription: "How the policy is enforced: `disabled`, `allow_all`, `advisory` (record decisions without blocking) or `block`.",
				Required:            true,
				Validators:          []validator.String{stringvalidator.OneOf(egressModes.Names()...)},
			},
			"deep_packet_inspection": schema.BoolAttribute{
				MarkdownDescription: "Enables HTTP and HTTPS interception. Required by `proxy` and `inject` rules. Defaults to `false`.",
				Optional:            true,
				Computed:            true,
				Default:             booldefault.StaticBool(false),
			},
			"additional_rulesets": schema.ListAttribute{
				MarkdownDescription: "Tags of Namespace-managed rulesets, appended after `rules`. At most 10; unknown tags are rejected.",
				ElementType:         types.StringType,
				Optional:            true,
				Validators:          []validator.List{listvalidator.SizeAtMost(10)},
			},
			"rules": schema.ListNestedAttribute{
				MarkdownDescription: "Rules applied, in order, to outbound connections. At most 50.",
				Optional:            true,
				Validators:          []validator.List{listvalidator.SizeAtMost(50)},
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"op": schema.StringAttribute{
							MarkdownDescription: "`allow`, `proxy` (requires `proxy`) or `inject` (requires `inject`).",
							Required:            true,
							Validators:          []validator.String{stringvalidator.OneOf(egressRuleOps.Names()...)},
						},
						"match_domains": schema.ListAttribute{
							MarkdownDescription: "Domains the rule applies to, between 1 and 100. A leading `*.` matches the domain and its subdomains.",
							ElementType:         types.StringType,
							Required:            true,
							Validators:          []validator.List{listvalidator.SizeBetween(1, 100)},
						},
						"proxy": schema.SingleNestedAttribute{
							MarkdownDescription: "Routes matching traffic through another host.",
							Optional:            true,
							Attributes: map[string]schema.Attribute{
								"via_domain": schema.StringAttribute{
									MarkdownDescription: "Hostname or `host:port` to proxy through.",
									Required:            true,
								},
							},
						},
						"inject": schema.SingleNestedAttribute{
							MarkdownDescription: "Injects a header into matching HTTP requests. Set exactly one of `value`, `from_secret_id` or `from_endpoint`.",
							Optional:            true,
							Attributes: map[string]schema.Attribute{
								"header_name": schema.StringAttribute{Required: true, MarkdownDescription: "Name of the header to set, for example `Authorization`."},
								"value": schema.StringAttribute{
									MarkdownDescription: "Plaintext header value. Prefer `from_secret_id`: the value is stored in Terraform state.",
									Optional:            true,
									Sensitive:           true,
								},
								"from_secret_id": schema.StringAttribute{
									MarkdownDescription: "ID of a Namespace Vault secret (`sec_...`) holding the value.",
									Optional:            true,
								},
								"from_endpoint": schema.SingleNestedAttribute{
									MarkdownDescription: "Fetches the value from an HTTP endpoint with GET.",
									Optional:            true,
									Attributes: map[string]schema.Attribute{
										"url": schema.StringAttribute{Required: true, MarkdownDescription: "URL that returns the header value."},
										"headers": schema.ListNestedAttribute{
											MarkdownDescription: "Headers sent to the endpoint. Set exactly one of `value` or `from_secret_id` on each.",
											Optional:            true,
											NestedObject: schema.NestedAttributeObject{
												Attributes: map[string]schema.Attribute{
													"name":           schema.StringAttribute{Required: true, MarkdownDescription: "Header name."},
													"value":          schema.StringAttribute{Optional: true, Sensitive: true, MarkdownDescription: "Plaintext header value. Prefer `from_secret_id`: the value is stored in Terraform state."},
													"from_secret_id": schema.StringAttribute{Optional: true, MarkdownDescription: "ID of a Namespace Vault secret (`sec_...`) holding the value."},
												},
											},
										},
									},
								},
								"resolution_policy": schema.StringAttribute{
									MarkdownDescription: "`once` (resolve the value once and keep using it; requires `from_secret_id` or `from_endpoint`) or `when_stale` (requires `from_endpoint`; refreshes following the endpoint's `Cache-Control: max-age`, at most every 10 seconds). When unset, the value is resolved once.",
									Optional:            true,
									Validators:          []validator.String{stringvalidator.OneOf(resolutionPolicies.Names()...)},
								},
							},
						},
					},
				},
			},
			"revision": schema.Int64Attribute{
				MarkdownDescription: "Server-side revision. Updates and deletes fail if it no longer matches, which means the policy was changed outside Terraform.",
				Computed:            true,
			},
		},
	}
}

func (r *egressPolicyResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData != nil {
		r.clients = req.ProviderData.(*clients)
	}
}

// ValidateConfig catches inconsistencies the API would reject, at plan time.
func (r *egressPolicyResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var m egressPolicyModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}

	for i, rule := range m.Rules {
		p := path.Root("rules").AtListIndex(i)
		if rule.Op.IsUnknown() {
			continue
		}

		op := rule.Op.ValueString()
		if op != "proxy" && rule.Proxy != nil {
			resp.Diagnostics.AddAttributeError(p.AtName("proxy"), "Invalid rule", fmt.Sprintf("proxy can only be set when op is \"proxy\", not %q.", op))
		}
		if op != "inject" && rule.Inject != nil {
			resp.Diagnostics.AddAttributeError(p.AtName("inject"), "Invalid rule", fmt.Sprintf("inject can only be set when op is \"inject\", not %q.", op))
		}
		if op == "proxy" && rule.Proxy == nil {
			resp.Diagnostics.AddAttributeError(p.AtName("proxy"), "Invalid rule", "A proxy rule requires proxy.")
		}
		if op == "inject" && rule.Inject == nil {
			resp.Diagnostics.AddAttributeError(p.AtName("inject"), "Invalid rule", "An inject rule requires inject.")
		}
		if (op == "proxy" || op == "inject") && !m.DeepPacketInspection.IsUnknown() && !m.DeepPacketInspection.ValueBool() {
			resp.Diagnostics.AddAttributeError(p.AtName("op"), "Invalid rule", fmt.Sprintf("%s rules require deep_packet_inspection = true.", op))
		}

		if in := rule.Inject; in != nil {
			validateInjectConfig(p.AtName("inject"), in, &resp.Diagnostics)
		}
	}
}

func validateInjectConfig(p path.Path, in *egressInjectModel, diags *diag.Diagnostics) {
	if in.Value.IsUnknown() || in.FromSecretID.IsUnknown() || in.ResolutionPolicy.IsUnknown() {
		return
	}

	sources := 0
	if !in.Value.IsNull() {
		sources++
	}
	if !in.FromSecretID.IsNull() {
		sources++
	}
	if in.FromEndpoint != nil {
		sources++
	}
	if sources != 1 {
		diags.AddAttributeError(p, "Invalid inject", "Set exactly one of value, from_secret_id or from_endpoint.")
	}

	switch in.ResolutionPolicy.ValueString() {
	case "once":
		if in.FromSecretID.IsNull() && in.FromEndpoint == nil {
			diags.AddAttributeError(p.AtName("resolution_policy"), "Invalid inject", "resolution_policy \"once\" requires from_secret_id or from_endpoint.")
		}
	case "when_stale":
		if in.FromEndpoint == nil {
			diags.AddAttributeError(p.AtName("resolution_policy"), "Invalid inject", "resolution_policy \"when_stale\" requires from_endpoint.")
		}
	}

	if in.FromEndpoint != nil {
		for j, h := range in.FromEndpoint.Headers {
			if h.Value.IsUnknown() || h.FromSecretID.IsUnknown() {
				continue
			}
			if h.Value.IsNull() == h.FromSecretID.IsNull() {
				diags.AddAttributeError(p.AtName("from_endpoint").AtName("headers").AtListIndex(j), "Invalid header", "Set exactly one of value or from_secret_id.")
			}
		}
	}
}

func (r *egressPolicyResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan egressPolicyModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	_, err := r.clients.egress.CreateEgressPolicy(ctx, &networkv1beta.CreateEgressPolicyRequest{Policy: egressPolicyToProto(plan)})
	if err != nil {
		resp.Diagnostics.AddError("Failed to create egress policy", apiError(err))
		return
	}

	r.readInto(ctx, plan, &resp.State, &resp.Diagnostics)
}

func (r *egressPolicyResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state egressPolicyModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	got, err := r.clients.egress.GetEgressPolicy(ctx, &networkv1beta.GetEgressPolicyRequest{Tag: state.Tag.ValueString()})
	if isNotFound(err) {
		resp.State.RemoveResource(ctx)
		return
	} else if err != nil {
		resp.Diagnostics.AddError("Failed to read egress policy", apiError(err))
		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, egressPolicyFromProto(got.GetPolicy(), got.GetRevision(), state))...)
}

func (r *egressPolicyResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state egressPolicyModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	_, err := r.clients.egress.UpdateEgressPolicy(ctx, &networkv1beta.UpdateEgressPolicyRequest{
		Policy:        egressPolicyToProto(plan),
		MatchRevision: state.Revision.ValueInt64(),
	})
	if err != nil {
		addEgressWriteError(&resp.Diagnostics, "Failed to update egress policy", err)
		return
	}

	r.readInto(ctx, plan, &resp.State, &resp.Diagnostics)
}

func (r *egressPolicyResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state egressPolicyModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	delReq := &networkv1beta.DeleteEgressPolicyRequest{Tag: state.Tag.ValueString()}
	if rev := state.Revision.ValueInt64(); rev > 0 {
		delReq.MatchRevision = &rev
	}

	if _, err := r.clients.egress.DeleteEgressPolicy(ctx, delReq); err != nil && !isNotFound(err) {
		addEgressWriteError(&resp.Diagnostics, "Failed to delete egress policy", err)
	}
}

// addEgressWriteError reports a failed write, explaining revision conflicts.
func addEgressWriteError(diags *diag.Diagnostics, summary string, err error) {
	st := apiError(err)
	if isFailedPrecondition(err) {
		diags.AddError("Egress policy changed outside Terraform",
			fmt.Sprintf("The policy was modified since Terraform last read it: %s. Run `terraform apply -refresh-only` (or plan again) to pick up the current version.", st))
		return
	}
	diags.AddError(summary, st)
}

func (r *egressPolicyResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("tag"), req.ID)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
}

// readInto fetches the policy after a write and stores it, using the plan as
// the prior value for null handling.
func (r *egressPolicyResource) readInto(ctx context.Context, plan egressPolicyModel, state stateSetter, diags *diag.Diagnostics) {
	got, err := r.clients.egress.GetEgressPolicy(ctx, &networkv1beta.GetEgressPolicyRequest{Tag: plan.Tag.ValueString()})
	if err != nil {
		diags.AddError("Failed to read egress policy after writing it", apiError(err))
		return
	}
	diags.Append(state.Set(ctx, egressPolicyFromProto(got.GetPolicy(), got.GetRevision(), plan))...)
}

type stateSetter interface {
	Set(ctx context.Context, val any) diag.Diagnostics
}

func egressPolicyToProto(m egressPolicyModel) *networkv1beta.EgressPolicy {
	spec := &networkv1beta.EgressPolicySpec{
		Mode:                 egressModes.ToProto(m.Mode),
		DeepPacketInspection: m.DeepPacketInspection.ValueBool(),
		AdditionalRulesets:   stringsTo(m.AdditionalRulesets),
	}

	for _, r := range m.Rules {
		rule := &networkv1beta.EgressPolicySpec_Rule{
			Op:      egressRuleOps.ToProto(r.Op),
			Matcher: &networkv1beta.EgressPolicySpec_Matcher{MatchDomains: stringsTo(r.MatchDomains)},
		}
		if r.Proxy != nil {
			rule.Proxy = &networkv1beta.EgressPolicySpec_ProxyOpts{ViaDomain: r.Proxy.ViaDomain.ValueString()}
		}
		if in := r.Inject; in != nil {
			rule.Inject = &networkv1beta.EgressPolicySpec_InjectOpts{
				HeaderName:       in.HeaderName.ValueString(),
				Value:            in.Value.ValueString(),
				FromSecretId:     in.FromSecretID.ValueString(),
				ResolutionPolicy: resolutionPolicies.ToProto(in.ResolutionPolicy),
			}
			if ep := in.FromEndpoint; ep != nil {
				fe := &networkv1beta.EgressPolicySpec_InjectOpts_FromEndpoint{Url: ep.URL.ValueString()}
				for _, h := range ep.Headers {
					header := &stdlib.HttpHeader{Name: h.Name.ValueString()}
					if !h.FromSecretID.IsNull() {
						header.ValueFrom = &stdlib.ResolvableValue{FromSecretId: h.FromSecretID.ValueString()}
					} else {
						header.ValueFrom = &stdlib.ResolvableValue{Static: h.Value.ValueString()}
					}
					fe.Headers = append(fe.Headers, header)
				}
				rule.Inject.FromEndpoint = fe
			}
		}
		spec.Rules = append(spec.Rules, rule)
	}

	return &networkv1beta.EgressPolicy{
		Tag:         m.Tag.ValueString(),
		Description: m.Description.ValueString(),
		Spec:        spec,
	}
}

// egressPolicyFromProto converts a policy returned by the API. prior is the
// plan or state, used to keep null and empty values stable.
func egressPolicyFromProto(p *networkv1beta.EgressPolicy, revision int64, prior egressPolicyModel) egressPolicyModel {
	spec := p.GetSpec()
	m := egressPolicyModel{
		ID:                   types.StringValue(p.GetTag()),
		Tag:                  types.StringValue(p.GetTag()),
		Description:          stringFrom(p.GetDescription(), prior.Description),
		Mode:                 egressModes.FromProto(spec.GetMode()),
		DeepPacketInspection: types.BoolValue(spec.GetDeepPacketInspection()),
		AdditionalRulesets:   stringsFrom(spec.GetAdditionalRulesets(), prior.AdditionalRulesets),
		Revision:             types.Int64Value(revision),
	}

	if len(spec.GetRules()) == 0 && prior.Rules != nil {
		m.Rules = []egressRuleModel{}
	}

	for i, r := range spec.GetRules() {
		var pr egressRuleModel
		if i < len(prior.Rules) {
			pr = prior.Rules[i]
		}

		rule := egressRuleModel{
			Op:           egressRuleOps.FromProto(r.GetOp()),
			MatchDomains: stringsFrom(r.GetMatcher().GetMatchDomains(), pr.MatchDomains),
		}

		if r.GetProxy() != nil {
			rule.Proxy = &egressProxyModel{ViaDomain: types.StringValue(r.GetProxy().GetViaDomain())}
		}

		if in := r.GetInject(); in != nil {
			var pin egressInjectModel
			if pr.Inject != nil {
				pin = *pr.Inject
			}

			rule.Inject = &egressInjectModel{
				HeaderName:       types.StringValue(in.GetHeaderName()),
				Value:            stringFrom(in.GetValue(), pin.Value),
				FromSecretID:     stringFrom(in.GetFromSecretId(), pin.FromSecretID),
				ResolutionPolicy: resolutionPolicies.FromProto(in.GetResolutionPolicy()),
			}

			if ep := in.GetFromEndpoint(); ep != nil {
				var pep egressEndpointModel
				if pin.FromEndpoint != nil {
					pep = *pin.FromEndpoint
				}

				endpoint := &egressEndpointModel{URL: types.StringValue(ep.GetUrl())}
				if len(ep.GetHeaders()) == 0 && pep.Headers != nil {
					endpoint.Headers = []egressHeaderModel{}
				}
				for _, h := range ep.GetHeaders() {
					header := egressHeaderModel{
						Name:         types.StringValue(h.GetName()),
						Value:        types.StringNull(),
						FromSecretID: types.StringNull(),
					}
					switch {
					case h.GetValueFrom().GetFromSecretId() != "":
						header.FromSecretID = types.StringValue(h.GetValueFrom().GetFromSecretId())
					case h.GetValueFrom().GetStatic() != "":
						header.Value = types.StringValue(h.GetValueFrom().GetStatic())
					case h.GetValue() != "":
						header.Value = types.StringValue(h.GetValue())
					}
					endpoint.Headers = append(endpoint.Headers, header)
				}
				rule.Inject.FromEndpoint = endpoint
			}
		}

		m.Rules = append(m.Rules, rule)
	}

	return m
}
