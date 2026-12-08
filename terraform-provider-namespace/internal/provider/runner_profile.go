package provider

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
	computev1beta "namespacelabs.dev/integrations/proto/namespace/cloud/compute/v1beta"
	githubv1beta "namespacelabs.dev/integrations/proto/namespace/cloud/github/v1beta"
	iamv1beta "namespacelabs.dev/integrations/proto/namespace/cloud/iam/v1beta"
	networkv1beta "namespacelabs.dev/integrations/proto/namespace/cloud/network/v1beta"
	"namespacelabs.dev/integrations/proto/namespace/stdlib"
)

const defaultImageBuildTimeout = 30 * time.Minute

var (
	builderModes = newEnumMap(map[string]githubv1beta.BuilderMode{
		"remote_builder": githubv1beta.BuilderMode_USE_REMOTE_BUILDER,
		"local_cache":    githubv1beta.BuilderMode_USE_LOCAL_CACHE,
		"no_caching":     githubv1beta.BuilderMode_NO_CACHING,
	})
	accessLevels = newEnumMap(map[string]githubv1beta.AccessLevel{
		"permissive": githubv1beta.AccessLevel_ACCESS_LEVEL_PERMISSIVE,
		"limited":    githubv1beta.AccessLevel_ACCESS_LEVEL_LIMITED,
		"restricted": githubv1beta.AccessLevel_ACCESS_LEVEL_RESTRICTED,
		"custom":     githubv1beta.AccessLevel_ACCESS_LEVEL_CUSTOM,
	})
	networkEgressModes = newEnumMap(map[string]githubv1beta.NetworkPolicy_EgressPolicy{
		"none":              githubv1beta.NetworkPolicy_EGRESS_POLICY_NONE,
		"domain_allow_list": githubv1beta.NetworkPolicy_EGRESS_POLICY_DOMAIN_ALLOW_LIST,
		"tag":               githubv1beta.NetworkPolicy_EGRESS_POLICY_TAG,
	})
	imageStatuses = newEnumMap(map[string]githubv1beta.CustomRunnerImageStatus_Status{
		"building": githubv1beta.CustomRunnerImageStatus_BUILDING,
		"failed":   githubv1beta.CustomRunnerImageStatus_FAILED,
		"ready":    githubv1beta.CustomRunnerImageStatus_READY,
	})

	profileTagRegex = regexp.MustCompile(`^[a-z0-9-]+$`)
)

const profileTagPrefix = "namespace-profile-"

type runnerProfileModel struct {
	ID                   types.String   `tfsdk:"id"`
	Tag                  types.String   `tfsdk:"tag"`
	Description          types.String   `tfsdk:"description"`
	OS                   types.String   `tfsdk:"os"`
	Emoji                types.String   `tfsdk:"emoji"`
	InstanceShape        *instanceShape `tfsdk:"instance_shape"`
	BuilderMode          types.String   `tfsdk:"builder_mode"`
	CacheVolumes         []cacheVolume  `tfsdk:"cache_volumes"`
	CustomImage          *customImage   `tfsdk:"custom_image"`
	NetworkPolicy        *networkPolicy `tfsdk:"network_policy"`
	AccessLevel          types.String   `tfsdk:"access_level"`
	CustomPermissions    []permission   `tfsdk:"custom_permissions"`
	ExperimentalFeatures types.Set      `tfsdk:"experimental_features"`
	SwapSizeMB           types.Int64    `tfsdk:"swap_size_mb"`
	WaitForImage         types.Bool     `tfsdk:"wait_for_image"`
	RebuildTriggers      types.Map      `tfsdk:"rebuild_triggers"`
	Timeouts             timeouts.Value `tfsdk:"timeouts"`
	Version              types.Int64    `tfsdk:"version"`
	CreatedAt            types.String   `tfsdk:"created_at"`
	UpdatedAt            types.String   `tfsdk:"updated_at"`
	ImageRef             types.String   `tfsdk:"image_ref"`
	ImageStatus          types.String   `tfsdk:"image_status"`
	ImageBuildError      types.String   `tfsdk:"image_build_error"`
}

type instanceShape struct {
	VirtualCPU      types.Int64  `tfsdk:"virtual_cpu"`
	MemoryMegabytes types.Int64  `tfsdk:"memory_megabytes"`
	MachineArch     types.String `tfsdk:"machine_arch"`
	OS              types.String `tfsdk:"os"`
	Selectors       types.Map    `tfsdk:"selectors"`
}

type cacheVolume struct {
	SizeGB                  types.Int64    `tfsdk:"size_gb"`
	ReservedSizeGB          types.Int64    `tfsdk:"reserved_size_gb"`
	ContainerCache          types.Bool     `tfsdk:"container_cache"`
	BuildkitCache           types.Bool     `tfsdk:"buildkit_cache"`
	GitMirror               types.Bool     `tfsdk:"git_mirror"`
	RunnerToolsCache        types.Bool     `tfsdk:"runner_tools_cache"`
	RunnerActionsCache      types.Bool     `tfsdk:"runner_actions_cache"`
	AllowCommitFromBranches []types.String `tfsdk:"allow_commit_from_branches"`
}

type customImage struct {
	Dockerfile  types.String `tfsdk:"dockerfile"`
	AptPackages types.Set    `tfsdk:"apt_packages"`
}

type networkPolicy struct {
	Egress          types.String   `tfsdk:"egress"`
	DomainAllowList []types.String `tfsdk:"domain_allow_list"`
	Advisory        types.Bool     `tfsdk:"advisory"`
	EgressPolicyTag types.String   `tfsdk:"egress_policy_tag"`
}

type permission struct {
	ResourceType types.String   `tfsdk:"resource_type"`
	ResourceID   types.String   `tfsdk:"resource_id"`
	Actions      []types.String `tfsdk:"actions"`
}

type runnerProfileResource struct {
	clients *clients
}

var (
	_ resource.ResourceWithConfigure      = &runnerProfileResource{}
	_ resource.ResourceWithImportState    = &runnerProfileResource{}
	_ resource.ResourceWithValidateConfig = &runnerProfileResource{}
)

func newRunnerProfileResource() resource.Resource { return &runnerProfileResource{} }

func (r *runnerProfileResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_runner_profile"
}

func (r *runnerProfileResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	falseDefault := func(desc string) schema.BoolAttribute {
		return schema.BoolAttribute{MarkdownDescription: desc, Optional: true, Computed: true, Default: booldefault.StaticBool(false)}
	}

	resp.Schema = schema.Schema{
		MarkdownDescription: "A GitHub Actions runner profile. Workflows select it with `runs-on: namespace-profile-<tag>`.\n\n" +
			"Updates replace the whole profile, so settings managed only in the dashboard (such as label aliases or concurrency limits) are cleared when Terraform updates the profile.\n\n" +
			"## Custom image builds\n\n" +
			"When `custom_image` is set, creating or updating the profile starts an image build. By default, apply waits for it " +
			"(up to the `create` or `update` timeout, 30 minutes by default) and fails if the build fails. A build that fails or times out while " +
			"the profile is being created leaves the profile in state but marked as tainted, so the next apply deletes it and creates " +
			"a new one (with a new `id`). With `wait_for_image = false`, apply returns immediately, and `image_status` stays " +
			"`building` until a later refresh.\n\n" +
			"## Egress policies\n\n" +
			"Set `network_policy.egress_policy_tag` to a `namespace_egress_policy` resource's `tag` attribute (not a literal string), " +
			"so that Terraform creates the policy before the profile and changes the profile before deleting the policy. " +
			"Changing the policy's `tag` replaces the policy, and by default Terraform deletes the old policy before the profile moves to the new tag; " +
			"set `lifecycle { create_before_destroy = true }` on the policy to avoid that gap. " +
			"A newly created policy can take a short time to become visible to runner profiles; apply retries for up to 3 minutes " +
			"(or the resource timeout, if shorter) while it does.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				MarkdownDescription: "Profile ID (`ghpf_...`).",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"tag": schema.StringAttribute{
				MarkdownDescription: "Profile name, used as `runs-on: namespace-profile-<tag>`. Lowercase letters, digits and dashes, at most 63 characters, without the `namespace-profile-` prefix. `default` and `default-arm64` are reserved for the built-in profiles (use the `namespace_runner_profile` data source to read them). Can be changed in place.",
				Required:            true,
				Validators: []validator.String{
					stringvalidator.LengthBetween(1, 63),
					stringvalidator.RegexMatches(profileTagRegex, "must contain only lowercase letters, digits and dashes (without the \"namespace-profile-\" prefix)"),
					stringvalidator.NoneOf("default", "default-arm64"),
				},
			},
			"description": schema.StringAttribute{
				MarkdownDescription: "Description shown in the dashboard. At most 256 characters.",
				Optional:            true,
				Validators:          []validator.String{stringvalidator.LengthAtMost(256)},
			},
			"os": schema.StringAttribute{
				MarkdownDescription: "Runner OS image, for example `ubuntu-24.04`, `sequoia` (macOS) or `windows-2025`. Must be an image for `instance_shape.os`; unsupported values are rejected with the list of supported images.",
				Required:            true,
			},
			"emoji": schema.StringAttribute{MarkdownDescription: "Emoji that identifies the profile in the dashboard.", Optional: true},
			"instance_shape": schema.SingleNestedAttribute{
				MarkdownDescription: "Size and platform of the runner instances.",
				Required:            true,
				Attributes: map[string]schema.Attribute{
					"virtual_cpu":      schema.Int64Attribute{Required: true, MarkdownDescription: "Number of virtual CPUs."},
					"memory_megabytes": schema.Int64Attribute{Required: true, MarkdownDescription: "Memory in megabytes. Must be a multiple of 1024."},
					"machine_arch": schema.StringAttribute{
						MarkdownDescription: "CPU architecture: `amd64` or `arm64`.",
						Required:            true,
						Validators:          []validator.String{stringvalidator.OneOf("amd64", "arm64")},
					},
					"os": schema.StringAttribute{
						MarkdownDescription: "Instance platform: `linux` (default), `macos` or `windows`. macOS and Windows profiles don't support `container_cache`, `buildkit_cache` or `swap_size_mb`, and Windows profiles don't support `network_policy` egress restrictions unless they are enabled for the workspace.",
						Optional:            true,
						Computed:            true,
						Default:             stringdefault.StaticString("linux"),
						Validators:          []validator.String{stringvalidator.OneOf("linux", "macos", "windows")},
					},
					"selectors": schema.MapAttribute{
						MarkdownDescription: "Additional instance selection constraints. See https://namespace.so/docs/architecture/compute/macos#available-selectors.",
						ElementType:         types.StringType,
						Optional:            true,
					},
				},
			},
			"builder_mode": schema.StringAttribute{
				MarkdownDescription: "How container builds run: `remote_builder`, `local_cache` (requires a cache volume) or `no_caching` (default).",
				Optional:            true,
				Computed:            true,
				Default:             stringdefault.StaticString("no_caching"),
				Validators:          []validator.String{stringvalidator.OneOf(builderModes.Names()...)},
			},
			"cache_volumes": schema.ListNestedAttribute{
				MarkdownDescription: "Cache volumes persisted across runs. Required when `builder_mode = \"local_cache\"`.",
				Optional:            true,
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"size_gb":                    schema.Int64Attribute{Required: true, MarkdownDescription: "Total size of the volume, in gigabytes. The workspace sets the minimum and maximum size."},
						"reserved_size_gb":           schema.Int64Attribute{Optional: true, MarkdownDescription: "Free space, in gigabytes, kept available on every run. The volume grows beyond `size_gb` if needed. `size_gb + reserved_size_gb` must fit within the workspace's maximum volume size."},
						"container_cache":            falseDefault("Cache container images (Linux only)."),
						"buildkit_cache":             falseDefault("Cache BuildKit state (Linux only)."),
						"git_mirror":                 falseDefault("Keep a git mirror of checked out repositories."),
						"runner_tools_cache":         falseDefault("Cache GitHub runner tools."),
						"runner_actions_cache":       falseDefault("Cache GitHub Actions."),
						"allow_commit_from_branches": schema.ListAttribute{ElementType: types.StringType, Optional: true, MarkdownDescription: "Branches allowed to commit to the cache. Supports `*` wildcards. When unset, every branch can commit."},
					},
				},
			},
			"custom_image": schema.SingleNestedAttribute{
				MarkdownDescription: "Builds a custom runner image on top of the base image. Set `apt_packages`, `dockerfile`, or both. A `dockerfile` replaces the Dockerfile Namespace generates from `apt_packages`, so when both are set, packages are installed only if your Dockerfile installs them.",
				Optional:            true,
				Attributes: map[string]schema.Attribute{
					"dockerfile": schema.StringAttribute{
						MarkdownDescription: "Dockerfile contents, for example `file(\"runner.Dockerfile\")`. The base image is passed as the build argument `NAMESPACE_BASE_IMAGE_REF`.",
						Optional:            true,
					},
					"apt_packages": schema.SetAttribute{
						MarkdownDescription: "Ubuntu packages to install.",
						ElementType:         types.StringType,
						Optional:            true,
					},
				},
			},
			"network_policy": schema.SingleNestedAttribute{
				MarkdownDescription: "Outbound network restrictions for runners.",
				Optional:            true,
				Attributes: map[string]schema.Attribute{
					"egress": schema.StringAttribute{
						MarkdownDescription: "`none`, `domain_allow_list` or `tag` (apply the workspace egress policy named by `egress_policy_tag`). `domain_allow_list` and `tag` are not supported on Windows (or on some other platforms) unless they are enabled for the workspace.",
						Required:            true,
						Validators:          []validator.String{stringvalidator.OneOf(networkEgressModes.Names()...)},
					},
					"domain_allow_list": schema.ListAttribute{
						MarkdownDescription: "Allowed domains when `egress = \"domain_allow_list\"`. A leading `*.` matches the domain and its subdomains.",
						ElementType:         types.StringType,
						Optional:            true,
					},
					"advisory": schema.BoolAttribute{
						MarkdownDescription: "Record egress decisions without blocking. Only with `egress = \"domain_allow_list\"`.",
						Optional:            true,
						Computed:            true,
						Default:             booldefault.StaticBool(false),
					},
					"egress_policy_tag": schema.StringAttribute{
						MarkdownDescription: "Tag of the egress policy to apply when `egress = \"tag\"`. Use a reference such as `namespace_egress_policy.<name>.tag` rather than a literal, so that Terraform orders changes to the policy and the profile correctly (see [Egress policies](#egress-policies)). The policy must exist.",
						Optional:            true,
					},
				},
			},
			"access_level": schema.StringAttribute{
				MarkdownDescription: "Which Namespace features runners can use: `permissive` (the default server-side), `limited`, `restricted` or `custom` (use `custom_permissions`).",
				Optional:            true,
				Validators:          []validator.String{stringvalidator.OneOf(accessLevels.Names()...)},
			},
			"custom_permissions": schema.ListNestedAttribute{
				MarkdownDescription: "Permissions granted to runners when `access_level = \"custom\"`. With `builder_mode = \"remote_builder\"` on Linux, they must include the `access` action on all builders (`resource_type = \"builder\"`, `resource_id = \"*\"`) and the `get` action on `tenant`. See https://namespace.so/docs/security/permissions for the available resource types and actions.",
				Optional:            true,
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"resource_type": schema.StringAttribute{Required: true, MarkdownDescription: "Resource type, for example `instance` or `vault/object`."},
						"resource_id":   schema.StringAttribute{Required: true, MarkdownDescription: "ID of the resource the permission applies to."},
						"actions":       schema.ListAttribute{ElementType: types.StringType, Required: true, MarkdownDescription: "Actions allowed on the resource, for example `create`, `list` or `describe`.", Validators: []validator.List{listvalidator.SizeAtLeast(1)}},
					},
				},
			},
			"experimental_features": schema.SetAttribute{MarkdownDescription: "Experimental features to enable for runners using this profile.", ElementType: types.StringType, Optional: true},
			"swap_size_mb": schema.Int64Attribute{
				MarkdownDescription: "Swap file size (Linux only), at most twice the instance memory.",
				Optional:            true,
				Validators:          []validator.Int64{int64validator.AtLeast(0)},
			},
			"wait_for_image": schema.BoolAttribute{
				MarkdownDescription: "Wait for custom image builds to finish during apply, and fail if the build fails. Defaults to `true`. See [Custom image builds](#custom-image-builds).",
				Optional:            true,
				Computed:            true,
				Default:             booldefault.StaticBool(true),
			},
			"rebuild_triggers": schema.MapAttribute{
				MarkdownDescription: "Arbitrary values that rebuild the custom image when they change, for example to pick up a newer base image. Has no effect without `custom_image`.",
				ElementType:         types.StringType,
				Optional:            true,
			},
			"timeouts": timeouts.Attributes(ctx, timeouts.Opts{
				Create:            true,
				Update:            true,
				CreateDescription: "How long to wait for the custom image build (and for a new egress policy to propagate) when creating the profile. Defaults to `30m`.",
				UpdateDescription: "How long to wait for the custom image build (and for a new egress policy to propagate) when updating the profile. Defaults to `30m`.",
			}),
			"version": schema.Int64Attribute{
				MarkdownDescription: "Server-side version. It increases on every update.",
				Computed:            true,
			},
			"created_at": schema.StringAttribute{
				MarkdownDescription: "Creation time, in RFC 3339 format.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"updated_at":        schema.StringAttribute{Computed: true, MarkdownDescription: "Last update time, in RFC 3339 format."},
			"image_ref":         schema.StringAttribute{Computed: true, MarkdownDescription: "Reference of the latest custom image build."},
			"image_status":      schema.StringAttribute{Computed: true, MarkdownDescription: "Status of the latest custom image build: `building`, `ready` or `failed`."},
			"image_build_error": schema.StringAttribute{Computed: true, MarkdownDescription: "Error of the latest failed custom image build."},
		},
	}
}

func (r *runnerProfileResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData != nil {
		r.clients = req.ProviderData.(*clients)
	}
}

func (r *runnerProfileResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var m runnerProfileModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if np := m.NetworkPolicy; np != nil && !np.Egress.IsUnknown() {
		p := path.Root("network_policy")
		egress := np.Egress.ValueString()
		if egress != "domain_allow_list" && len(np.DomainAllowList) > 0 {
			resp.Diagnostics.AddAttributeError(p.AtName("domain_allow_list"), "Invalid network policy", "domain_allow_list requires egress = \"domain_allow_list\".")
		}
		if egress != "domain_allow_list" && np.Advisory.ValueBool() {
			resp.Diagnostics.AddAttributeError(p.AtName("advisory"), "Invalid network policy", "advisory requires egress = \"domain_allow_list\".")
		}
		if egress != "tag" && !np.EgressPolicyTag.IsNull() && !np.EgressPolicyTag.IsUnknown() {
			resp.Diagnostics.AddAttributeError(p.AtName("egress_policy_tag"), "Invalid network policy", "egress_policy_tag requires egress = \"tag\".")
		}
		if egress == "tag" && np.EgressPolicyTag.IsNull() {
			resp.Diagnostics.AddAttributeError(p.AtName("egress_policy_tag"), "Invalid network policy", "egress = \"tag\" requires egress_policy_tag.")
		}
	}

	if ci := m.CustomImage; ci != nil && ci.Dockerfile.IsNull() && ci.AptPackages.IsNull() {
		resp.Diagnostics.AddAttributeError(path.Root("custom_image"), "Invalid custom image", "Set dockerfile, apt_packages, or both.")
	}

	if !m.AccessLevel.IsUnknown() && m.AccessLevel.ValueString() != "custom" && len(m.CustomPermissions) > 0 {
		resp.Diagnostics.AddAttributeError(path.Root("custom_permissions"), "Invalid permissions", "custom_permissions requires access_level = \"custom\".")
	}

	if !m.BuilderMode.IsUnknown() && m.BuilderMode.ValueString() == "local_cache" && m.CacheVolumes != nil && len(m.CacheVolumes) == 0 {
		resp.Diagnostics.AddAttributeError(path.Root("builder_mode"), "Invalid builder mode", "builder_mode = \"local_cache\" requires a cache volume.")
	}

	if s := m.InstanceShape; s != nil && !s.MemoryMegabytes.IsUnknown() && s.MemoryMegabytes.ValueInt64()%1024 != 0 {
		resp.Diagnostics.AddAttributeError(path.Root("instance_shape").AtName("memory_megabytes"), "Invalid instance shape", "memory_megabytes must be a multiple of 1024.")
	}
}

func (r *runnerProfileResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan runnerProfileModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	spec := runnerProfileSpecToProto(ctx, plan, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	timeout, d := plan.Timeouts.Create(ctx, defaultImageBuildTimeout)
	resp.Diagnostics.Append(d...)
	if resp.Diagnostics.HasError() {
		return
	}

	var created *githubv1beta.CreateProfileResponse
	err := retryEgressPropagation(ctx, r.clients, spec, timeout, func() (err error) {
		created, err = r.clients.profiles.CreateProfile(ctx, &githubv1beta.CreateProfileRequest{Spec: spec})
		return err
	})
	if err != nil {
		resp.Diagnostics.AddError("Failed to create runner profile", apiError(err))
		return
	}

	profile := created.GetProfile()
	// Save the profile right away, so that it is tracked even if waiting fails.
	resp.Diagnostics.Append(resp.State.Set(ctx, runnerProfileFromProto(ctx, profile, plan, &resp.Diagnostics))...)
	if resp.Diagnostics.HasError() {
		return
	}

	r.finishWrite(ctx, profile.GetProfileId(), plan, timeout, &resp.State, &resp.Diagnostics)
}

func (r *runnerProfileResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state runnerProfileModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	profile, err := r.find(ctx, state.ID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Failed to read runner profile", apiError(err))
		return
	}
	if profile == nil {
		resp.State.RemoveResource(ctx)
		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, runnerProfileFromProto(ctx, profile, state, &resp.Diagnostics))...)
}

func (r *runnerProfileResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state runnerProfileModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	id := state.ID.ValueString()
	newSpec := runnerProfileSpecToProto(ctx, plan, &resp.Diagnostics)
	oldSpec := runnerProfileSpecToProto(ctx, state, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	timeout, d := plan.Timeouts.Update(ctx, defaultImageBuildTimeout)
	resp.Diagnostics.Append(d...)
	if resp.Diagnostics.HasError() {
		return
	}

	startedBuild := false
	if !proto.Equal(newSpec, oldSpec) {
		var updated *githubv1beta.UpdateProfileResponse
		err := retryEgressPropagation(ctx, r.clients, newSpec, timeout, func() (err error) {
			updated, err = r.clients.profiles.UpdateProfile(ctx, &githubv1beta.UpdateProfileRequest{
				ProfileId:     id,
				Spec:          newSpec,
				UpdateVersion: state.Version.ValueInt64(),
			})
			return err
		})
		if err != nil {
			if isFailedPrecondition(err) && strings.Contains(err.Error(), "version did not match") {
				resp.Diagnostics.AddError("Runner profile changed outside Terraform",
					fmt.Sprintf("The profile was modified since Terraform last read it: %s. Plan again to pick up the current version.", apiError(err)))
			} else {
				resp.Diagnostics.AddError("Failed to update runner profile", apiError(err))
			}
			return
		}

		latest := latestImage(updated.GetProfile())
		startedBuild = latest != nil && latest.GetImageStatus().GetImageRef() != state.ImageRef.ValueString()
		resp.Diagnostics.Append(resp.State.Set(ctx, runnerProfileFromProto(ctx, updated.GetProfile(), plan, &resp.Diagnostics))...)
	}

	if !plan.RebuildTriggers.Equal(state.RebuildTriggers) && !startedBuild && plan.CustomImage != nil {
		if _, err := r.clients.profiles.RebuildProfileImage(ctx, &githubv1beta.RebuildProfileImageRequest{ProfileId: id}); err != nil {
			resp.Diagnostics.AddError("Failed to rebuild custom runner image", apiError(err))
			return
		}
	}

	r.finishWrite(ctx, id, plan, timeout, &resp.State, &resp.Diagnostics)
}

func (r *runnerProfileResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state runnerProfileModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	_, err := r.clients.profiles.DeleteProfile(ctx, &githubv1beta.DeleteProfileRequest{ProfileId: state.ID.ValueString()})
	if err != nil && !isNotFound(err) {
		resp.Diagnostics.AddError("Failed to delete runner profile", apiError(err))
	}
}

// ImportState accepts a profile ID (ghpf_...) or "tag:<tag>".
func (r *runnerProfileResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	id := req.ID
	if tag, ok := strings.CutPrefix(req.ID, "tag:"); ok {
		list, err := r.clients.profiles.ListProfiles(ctx, &emptypb.Empty{})
		if err != nil {
			resp.Diagnostics.AddError("Failed to list runner profiles", apiError(err))
			return
		}
		id = ""
		for _, p := range list.GetProfiles() {
			if p.GetSpec().GetTag() == strings.TrimPrefix(tag, profileTagPrefix) {
				id = p.GetProfileId()
			}
		}
		if id == "" {
			resp.Diagnostics.AddError("Runner profile not found", fmt.Sprintf("No runner profile has tag %q.", tag))
			return
		}
	}

	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
}

func (r *runnerProfileResource) find(ctx context.Context, id string) (*githubv1beta.RunnerProfileWithStatus, error) {
	return findProfile(ctx, r.clients, func(p *githubv1beta.RunnerProfileWithStatus) bool { return p.GetProfileId() == id })
}

func findProfile(ctx context.Context, c *clients, match func(*githubv1beta.RunnerProfileWithStatus) bool) (*githubv1beta.RunnerProfileWithStatus, error) {
	list, err := c.profiles.ListProfiles(ctx, &emptypb.Empty{})
	if err != nil {
		return nil, err
	}
	for _, p := range list.GetProfiles() {
		if match(p) {
			return p, nil
		}
	}
	return nil, nil
}

// finishWrite waits for a pending image build (if requested) and stores the
// final state of the profile.
func (r *runnerProfileResource) finishWrite(ctx context.Context, id string, plan runnerProfileModel, timeout time.Duration, state stateSetter, diags *diag.Diagnostics) {
	profile, err := r.find(ctx, id)
	if err != nil {
		diags.AddError("Failed to read runner profile", apiError(err))
		return
	}
	if profile == nil {
		diags.AddError("Runner profile disappeared", fmt.Sprintf("Runner profile %s was not found after writing it.", id))
		return
	}

	if plan.WaitForImage.ValueBool() && imageBuilding(profile) {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		ticker := time.NewTicker(r.clients.pollInterval)
		defer ticker.Stop()

		for imageBuilding(profile) {
			select {
			case <-ctx.Done():
				diags.Append(state.Set(ctx, runnerProfileFromProto(ctx, profile, plan, diags))...)
				diags.AddError("Timed out waiting for custom runner image",
					fmt.Sprintf("The image build for runner profile %s did not finish within %s. Increase timeouts or set wait_for_image = false.", id, timeout))
				return
			case <-ticker.C:
			}

			if profile, err = r.find(ctx, id); err != nil {
				diags.AddError("Failed to read runner profile", apiError(err))
				return
			} else if profile == nil {
				diags.AddError("Runner profile disappeared", fmt.Sprintf("Runner profile %s was deleted while waiting for its image build.", id))
				return
			}
		}
	}

	diags.Append(state.Set(ctx, runnerProfileFromProto(ctx, profile, plan, diags))...)

	if latest := latestImage(profile); plan.WaitForImage.ValueBool() && latest != nil &&
		latest.GetImageStatus().GetStatus() == githubv1beta.CustomRunnerImageStatus_FAILED {
		diags.AddError("Custom runner image build failed",
			fmt.Sprintf("Building %s failed: %s", latest.GetImageStatus().GetImageRef(), latest.GetImageStatus().GetLastBuildError()))
	}
}

// egressPropagationTimeout bounds how long profile writes are retried while a
// newly created egress policy propagates. The resource's timeout applies too,
// when shorter.
const egressPropagationTimeout = 3 * time.Minute

// retryEgressPropagation retries fn while it fails because the egress policy
// that spec references is not visible yet. Runner profile validation resolves
// egress policy tags against a cached copy of the workspace policy, so a
// policy created moments earlier in the same apply can be briefly reported as
// missing, or as deleted if its tag was deleted before. Those errors are
// indistinguishable from a reference to a policy that really is missing, so
// fn is only retried while the egress policy API says the policy exists.
func retryEgressPropagation(ctx context.Context, c *clients, spec *githubv1beta.RunnerProfileSpec, timeout time.Duration, fn func() error) error {
	tag := spec.GetNetworkPolicy().GetEgressPolicyTag()
	deadline := time.Now().Add(min(egressPropagationTimeout, timeout))
	for {
		err := fn()
		if tag == "" || !isEgressReferenceError(err) || time.Now().After(deadline) {
			return err
		}

		if _, getErr := c.egress.GetEgressPolicy(ctx, &networkv1beta.GetEgressPolicyRequest{Tag: tag}); getErr != nil {
			if !isNotFound(getErr) {
				tflog.Debug(ctx, "Failed to check whether the egress policy exists; not retrying", map[string]any{"error": getErr.Error()})
			}
			return err
		}

		tflog.Debug(ctx, "Egress policy not visible yet; retrying", map[string]any{"error": err.Error()})

		select {
		case <-ctx.Done():
			return err
		case <-time.After(c.pollInterval):
		}
	}
}

// isEgressReferenceError reports whether err is a runner profile validation
// error about a missing or deleted egress policy.
func isEgressReferenceError(err error) bool {
	if status.Code(err) != codes.InvalidArgument {
		return false
	}
	msg := status.Convert(err).Message()
	return strings.Contains(msg, "does not reference an existing policy") || strings.Contains(msg, "was deleted at")
}

func latestImage(p *githubv1beta.RunnerProfileWithStatus) *githubv1beta.CustomRunnerImage {
	imgs := p.GetStatus().GetCustomRunnerImage()
	if len(imgs) == 0 {
		return nil
	}
	return imgs[len(imgs)-1]
}

func imageBuilding(p *githubv1beta.RunnerProfileWithStatus) bool {
	latest := latestImage(p)
	return latest != nil && latest.GetImageStatus().GetStatus() == githubv1beta.CustomRunnerImageStatus_BUILDING
}

func runnerProfileSpecToProto(ctx context.Context, m runnerProfileModel, diags *diag.Diagnostics) *githubv1beta.RunnerProfileSpec {
	spec := &githubv1beta.RunnerProfileSpec{
		Tag:                  m.Tag.ValueString(),
		Description:          m.Description.ValueString(),
		Os:                   m.OS.ValueString(),
		Emoji:                m.Emoji.ValueString(),
		BuilderMode:          builderModes.ToProto(m.BuilderMode),
		AccessLevel:          accessLevels.ToProto(m.AccessLevel),
		ExperimentalFeatures: setTo(ctx, m.ExperimentalFeatures, diags),
		SwapSizeMb:           int32(m.SwapSizeMB.ValueInt64()),
	}

	if s := m.InstanceShape; s != nil {
		spec.InstanceShape = &computev1beta.InstanceShape{
			VirtualCpu:      int32(s.VirtualCPU.ValueInt64()),
			MemoryMegabytes: int32(s.MemoryMegabytes.ValueInt64()),
			MachineArch:     s.MachineArch.ValueString(),
			Os:              s.OS.ValueString(),
		}
		if !s.Selectors.IsNull() && !s.Selectors.IsUnknown() {
			selectors := map[string]string{}
			diags.Append(s.Selectors.ElementsAs(ctx, &selectors, false)...)
			for _, k := range sortedKeys(selectors) {
				spec.InstanceShape.Selectors = append(spec.InstanceShape.Selectors, &stdlib.Label{Name: k, Value: selectors[k]})
			}
		}
	}

	for _, c := range m.CacheVolumes {
		spec.CacheVolumeSettings = append(spec.CacheVolumeSettings, &githubv1beta.CacheVolumeSettings{
			VolumeSizeGb:              int32(c.SizeGB.ValueInt64()),
			VolumeReservedSizeGb:      int32(c.ReservedSizeGB.ValueInt64()),
			BundledContainerCache:     c.ContainerCache.ValueBool(),
			BundledBuildkitCache:      c.BuildkitCache.ValueBool(),
			BundledGitMirror:          c.GitMirror.ValueBool(),
			BundledRunnerToolsCache:   c.RunnerToolsCache.ValueBool(),
			BundledRunnerActionsCache: c.RunnerActionsCache.ValueBool(),
			AllowCommitFromBranch:     stringsTo(c.AllowCommitFromBranches),
		})
	}

	if ci := m.CustomImage; ci != nil {
		spec.CustomRunnerImageSpec = &githubv1beta.CustomRunnerImageSpec{}
		if apt := setTo(ctx, ci.AptPackages, diags); len(apt) > 0 {
			spec.CustomRunnerImageSpec.UbuntuSpec = &githubv1beta.UbuntuBaseImageSpec{AptPackage: apt}
		}
		if df := ci.Dockerfile.ValueString(); df != "" {
			spec.CustomRunnerImageSpec.DockerSpec = &githubv1beta.DockerBaseImageSpec{DockerfileContent: df}
		}
	}

	if np := m.NetworkPolicy; np != nil {
		spec.NetworkPolicy = &githubv1beta.NetworkPolicy{
			Egress:                networkEgressModes.ToProto(np.Egress),
			EgressDomainAllowList: stringsTo(np.DomainAllowList),
			Advisory:              np.Advisory.ValueBool(),
			EgressPolicyTag:       np.EgressPolicyTag.ValueString(),
		}
	}

	for _, p := range m.CustomPermissions {
		spec.CustomPermissions = append(spec.CustomPermissions, &iamv1beta.Permission{
			ResourceType: p.ResourceType.ValueString(),
			ResourceId:   p.ResourceID.ValueString(),
			Actions:      stringsTo(p.Actions),
		})
	}

	return spec
}

// runnerProfileFromProto converts a profile returned by the API. prior is the
// plan or state; it provides values that only exist in Terraform and keeps
// null and empty values stable.
func runnerProfileFromProto(ctx context.Context, p *githubv1beta.RunnerProfileWithStatus, prior runnerProfileModel, diags *diag.Diagnostics) runnerProfileModel {
	spec := p.GetSpec()

	m := runnerProfileModel{
		ID:                   types.StringValue(p.GetProfileId()),
		Tag:                  types.StringValue(strings.TrimPrefix(spec.GetTag(), profileTagPrefix)),
		Description:          stringFrom(spec.GetDescription(), prior.Description),
		OS:                   types.StringValue(spec.GetOs()),
		Emoji:                stringFrom(spec.GetEmoji(), prior.Emoji),
		BuilderMode:          builderModes.FromProto(spec.GetBuilderMode()),
		AccessLevel:          accessLevels.FromProto(spec.GetAccessLevel()),
		ExperimentalFeatures: setFrom(ctx, spec.GetExperimentalFeatures(), prior.ExperimentalFeatures, diags),
		SwapSizeMB:           int64From(spec.GetSwapSizeMb(), prior.SwapSizeMB),
		WaitForImage:         prior.WaitForImage,
		RebuildTriggers:      prior.RebuildTriggers,
		Timeouts:             prior.Timeouts,
		Version:              types.Int64Value(p.GetVersion()),
		CreatedAt:            timestampValue(p.GetCreatedAt()),
		UpdatedAt:            timestampValue(p.GetUpdatedAt()),
		ImageRef:             types.StringNull(),
		ImageStatus:          types.StringNull(),
		ImageBuildError:      types.StringNull(),
	}

	if m.WaitForImage.IsNull() || m.WaitForImage.IsUnknown() {
		m.WaitForImage = types.BoolValue(true)
	}
	if m.RebuildTriggers.IsUnknown() {
		m.RebuildTriggers = types.MapNull(types.StringType)
	}
	if m.Timeouts.IsUnknown() {
		m.Timeouts = timeouts.Value{Object: types.ObjectNull(m.Timeouts.AttributeTypes(ctx))}
	}

	if s := spec.GetInstanceShape(); s != nil {
		var ps instanceShape
		if prior.InstanceShape != nil {
			ps = *prior.InstanceShape
		}
		shapeOS := s.GetOs()
		if shapeOS == "" {
			shapeOS = "linux"
		}
		m.InstanceShape = &instanceShape{
			VirtualCPU:      types.Int64Value(int64(s.GetVirtualCpu())),
			MemoryMegabytes: types.Int64Value(int64(s.GetMemoryMegabytes())),
			MachineArch:     types.StringValue(s.GetMachineArch()),
			OS:              types.StringValue(shapeOS),
			Selectors:       types.MapNull(types.StringType),
		}
		if len(s.GetSelectors()) > 0 || (!ps.Selectors.IsNull() && !ps.Selectors.IsUnknown()) {
			selectors := map[string]string{}
			for _, l := range s.GetSelectors() {
				selectors[l.GetName()] = l.GetValue()
			}
			v, d := types.MapValueFrom(ctx, types.StringType, selectors)
			diags.Append(d...)
			m.InstanceShape.Selectors = v
		}
	}

	if len(spec.GetCacheVolumeSettings()) == 0 && prior.CacheVolumes != nil {
		m.CacheVolumes = []cacheVolume{}
	}
	for i, c := range spec.GetCacheVolumeSettings() {
		var pc cacheVolume
		if i < len(prior.CacheVolumes) {
			pc = prior.CacheVolumes[i]
		}
		m.CacheVolumes = append(m.CacheVolumes, cacheVolume{
			SizeGB:                  types.Int64Value(int64(c.GetVolumeSizeGb())),
			ReservedSizeGB:          int64From(c.GetVolumeReservedSizeGb(), pc.ReservedSizeGB),
			ContainerCache:          types.BoolValue(c.GetBundledContainerCache()),
			BuildkitCache:           types.BoolValue(c.GetBundledBuildkitCache()),
			GitMirror:               types.BoolValue(c.GetBundledGitMirror()),
			RunnerToolsCache:        types.BoolValue(c.GetBundledRunnerToolsCache()),
			RunnerActionsCache:      types.BoolValue(c.GetBundledRunnerActionsCache()),
			AllowCommitFromBranches: stringsFrom(c.GetAllowCommitFromBranch(), pc.AllowCommitFromBranches),
		})
	}

	if ci := spec.GetCustomRunnerImageSpec(); ci != nil {
		var pci customImage
		if prior.CustomImage != nil {
			pci = *prior.CustomImage
		} else {
			pci = customImage{Dockerfile: types.StringNull(), AptPackages: types.SetNull(types.StringType)}
		}
		m.CustomImage = &customImage{
			Dockerfile:  stringFrom(ci.GetDockerSpec().GetDockerfileContent(), pci.Dockerfile),
			AptPackages: setFrom(ctx, ci.GetUbuntuSpec().GetAptPackage(), pci.AptPackages, diags),
		}
	}

	if np := spec.GetNetworkPolicy(); np != nil {
		var pnp networkPolicy
		if prior.NetworkPolicy != nil {
			pnp = *prior.NetworkPolicy
		} else {
			pnp = networkPolicy{EgressPolicyTag: types.StringNull()}
		}
		m.NetworkPolicy = &networkPolicy{
			Egress:          networkEgressModes.FromProto(np.GetEgress()),
			DomainAllowList: stringsFrom(np.GetEgressDomainAllowList(), pnp.DomainAllowList),
			Advisory:        types.BoolValue(np.GetAdvisory()),
			EgressPolicyTag: stringFrom(np.GetEgressPolicyTag(), pnp.EgressPolicyTag),
		}
	}

	if len(spec.GetCustomPermissions()) == 0 && prior.CustomPermissions != nil {
		m.CustomPermissions = []permission{}
	}
	for _, perm := range spec.GetCustomPermissions() {
		m.CustomPermissions = append(m.CustomPermissions, permission{
			ResourceType: types.StringValue(perm.GetResourceType()),
			ResourceID:   types.StringValue(perm.GetResourceId()),
			Actions:      stringsFrom(perm.GetActions(), []types.String{}),
		})
	}

	if latest := latestImage(p); latest != nil {
		st := latest.GetImageStatus()
		m.ImageRef = types.StringValue(st.GetImageRef())
		m.ImageStatus = imageStatuses.FromProto(st.GetStatus())
		if st.GetLastBuildError() != "" {
			m.ImageBuildError = types.StringValue(st.GetLastBuildError())
		}
	}

	return m
}

func timestampValue(ts *timestamppb.Timestamp) types.String {
	if ts == nil || ts.AsTime().IsZero() {
		return types.StringNull()
	}
	return types.StringValue(ts.AsTime().UTC().Format(time.RFC3339))
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
