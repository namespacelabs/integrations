package apitest

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/emptypb"
	computev1beta "namespacelabs.dev/integrations/proto/namespace/cloud/compute/v1beta"
	githubv1beta "namespacelabs.dev/integrations/proto/namespace/cloud/github/v1beta"
	iamv1beta "namespacelabs.dev/integrations/proto/namespace/cloud/iam/v1beta"
	networkv1beta "namespacelabs.dev/integrations/proto/namespace/cloud/network/v1beta"
)

func githubClient(t *testing.T, srv *Server) githubv1beta.ProfileServiceClient {
	t.Helper()
	cli, err := srv.GitHubClient(context.Background())
	require.NoError(t, err)
	t.Cleanup(func() { _ = cli.Close() })
	return cli.Profiles
}

func sequentialIDs() Option {
	n := 0
	return WithIDGenerator(func() string { n++; return fmt.Sprintf("id%06d", n) })
}

func fixedClock() (Option, *time.Time) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	return WithClock(func() time.Time { return now }), &now
}

func linuxSpec(tag string) *githubv1beta.RunnerProfileSpec {
	return &githubv1beta.RunnerProfileSpec{
		Tag: tag,
		Os:  "ubuntu-24.04",
		InstanceShape: &computev1beta.InstanceShape{
			VirtualCpu:      4,
			MemoryMegabytes: 8192,
			MachineArch:     "amd64",
		},
	}
}

func TestProfileLifecycle(t *testing.T) {
	ctx := context.Background()
	clock, now := fixedClock()
	srv := newTestServer(t, sequentialIDs(), clock, WithConfig(func() Config { c := DefaultConfig(); c.DisableDefaultProfiles = true; return c }()))
	cli := githubClient(t, srv)

	created, err := cli.CreateProfile(ctx, &githubv1beta.CreateProfileRequest{Spec: linuxSpec("ci")})
	require.NoError(t, err)

	p := created.GetProfile()
	assert.Equal(t, "ghpf_id000001", p.GetProfileId())
	assert.EqualValues(t, 1, p.GetVersion())
	assert.Equal(t, "ci", p.GetSpec().GetTag())
	assert.Equal(t, githubv1beta.BuilderMode_NO_CACHING, p.GetSpec().GetBuilderMode())
	assert.Equal(t, "linux", p.GetSpec().GetInstanceShape().GetOs())
	assert.Equal(t, "amd64", p.GetSpec().GetInstanceShape().GetMachineArch())
	assert.Equal(t, *now, p.GetCreatedAt().AsTime())
	assert.Nil(t, p.GetUpdatedAt())
	assert.Nil(t, p.GetSpec().GetCustomRunnerImageSpec())
	assert.NotNil(t, p.GetStatus())

	_, err = cli.CreateProfile(ctx, &githubv1beta.CreateProfileRequest{Spec: linuxSpec("ci")})
	requireStatus(t, err, codes.FailedPrecondition, "profile with same tag already exists")

	// Sending the full tag is accepted and normalized.
	_, err = cli.CreateProfile(ctx, &githubv1beta.CreateProfileRequest{Spec: linuxSpec("namespace-profile-ci")})
	requireStatus(t, err, codes.FailedPrecondition, "profile with same tag already exists")

	*now = now.Add(time.Minute)
	spec := linuxSpec("ci-renamed")
	spec.BuilderMode = githubv1beta.BuilderMode_USE_REMOTE_BUILDER
	upd, err := cli.UpdateProfile(ctx, &githubv1beta.UpdateProfileRequest{ProfileId: p.GetProfileId(), Spec: spec, UpdateVersion: 1})
	require.NoError(t, err)
	assert.EqualValues(t, 2, upd.GetProfile().GetVersion())
	assert.Equal(t, "ci-renamed", upd.GetProfile().GetSpec().GetTag())
	assert.Equal(t, githubv1beta.BuilderMode_USE_REMOTE_BUILDER, upd.GetProfile().GetSpec().GetBuilderMode())
	assert.Equal(t, *now, upd.GetProfile().GetUpdatedAt().AsTime())

	_, err = cli.UpdateProfile(ctx, &githubv1beta.UpdateProfileRequest{ProfileId: p.GetProfileId(), Spec: spec, UpdateVersion: 1})
	requireStatus(t, err, codes.FailedPrecondition, "version did not match")

	// update_version 0 skips the check, and every update bumps the version.
	upd, err = cli.UpdateProfile(ctx, &githubv1beta.UpdateProfileRequest{ProfileId: p.GetProfileId(), Spec: spec})
	require.NoError(t, err)
	assert.EqualValues(t, 3, upd.GetProfile().GetVersion())

	_, err = cli.UpdateProfile(ctx, &githubv1beta.UpdateProfileRequest{ProfileId: "ghpf_missing", Spec: spec})
	requireStatus(t, err, codes.NotFound, "failed to find profile")

	_, err = cli.UpdateProfile(ctx, &githubv1beta.UpdateProfileRequest{ProfileId: "nope", Spec: spec})
	requireStatus(t, err, codes.InvalidArgument, "invalid profile ID")

	_, err = cli.UpdateProfile(ctx, &githubv1beta.UpdateProfileRequest{ProfileId: "inst_abc", Spec: spec})
	requireStatus(t, err, codes.InvalidArgument, "invalid profile ID prefix")

	_, err = cli.DeleteProfile(ctx, &githubv1beta.DeleteProfileRequest{ProfileId: p.GetProfileId()})
	require.NoError(t, err)

	_, err = cli.DeleteProfile(ctx, &githubv1beta.DeleteProfileRequest{ProfileId: p.GetProfileId()})
	requireStatus(t, err, codes.NotFound, "profile not found")

	list, err := cli.ListProfiles(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	assert.Empty(t, list.GetProfiles())
}

func TestDefaultProfiles(t *testing.T) {
	ctx := context.Background()
	srv := newTestServer(t, sequentialIDs())
	cli := githubClient(t, srv)

	list, err := cli.ListProfiles(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	require.Len(t, list.GetProfiles(), 2)

	def := list.GetProfiles()[0]
	assert.Equal(t, "default", def.GetSpec().GetTag())
	assert.EqualValues(t, 0, def.GetVersion())
	assert.Nil(t, def.GetCreatedAt())
	assert.Equal(t, "", def.GetSpec().GetInstanceShape().GetOs())
	assert.Equal(t, "default-arm64", list.GetProfiles()[1].GetSpec().GetTag())

	_, err = cli.CreateProfile(ctx, &githubv1beta.CreateProfileRequest{Spec: linuxSpec("default")})
	requireStatus(t, err, codes.InvalidArgument, "default profiles cannot be created or updated")

	// Like production, DeleteProfile first creates missing defaults (it looks
	// the profile up through ListProfiles). So deleting both in turn leaves
	// "default": it is re-created while "default-arm64" is being deleted.
	for _, p := range list.GetProfiles() {
		_, err := cli.DeleteProfile(ctx, &githubv1beta.DeleteProfileRequest{ProfileId: p.GetProfileId()})
		require.NoError(t, err)
	}
	list, err = cli.ListProfiles(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	assert.Equal(t, []string{"default"}, profileTags(list.GetProfiles()))

	// With both gone, listing re-creates both.
	_, err = cli.DeleteProfile(ctx, &githubv1beta.DeleteProfileRequest{ProfileId: list.GetProfiles()[0].GetProfileId()})
	require.NoError(t, err)
	list, err = cli.ListProfiles(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	assert.Equal(t, []string{"default", "default-arm64"}, profileTags(list.GetProfiles()))

	// Like production, defaults are checked in order and the walk stops at
	// the first one that exists: a deleted "default" comes back...
	_, err = cli.DeleteProfile(ctx, &githubv1beta.DeleteProfileRequest{ProfileId: list.GetProfiles()[0].GetProfileId()})
	require.NoError(t, err)
	list, err = cli.ListProfiles(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"default", "default-arm64"}, profileTags(list.GetProfiles()))

	// ...but a deleted "default-arm64" does not, while "default" exists.
	for _, p := range list.GetProfiles() {
		if p.GetSpec().GetTag() == "default-arm64" {
			_, err = cli.DeleteProfile(ctx, &githubv1beta.DeleteProfileRequest{ProfileId: p.GetProfileId()})
			require.NoError(t, err)
		}
	}
	list, err = cli.ListProfiles(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	assert.Equal(t, []string{"default"}, profileTags(list.GetProfiles()))
}

func profileTags(profiles []*githubv1beta.RunnerProfileWithStatus) []string {
	var tags []string
	for _, p := range profiles {
		tags = append(tags, p.GetSpec().GetTag())
	}
	return tags
}

func TestRejectedCreateDoesNotConsumeIDs(t *testing.T) {
	ctx := context.Background()
	srv := newTestServer(t, sequentialIDs(), WithConfig(func() Config { c := DefaultConfig(); c.DisableDefaultProfiles = true; return c }()))
	cli := githubClient(t, srv)

	_, err := cli.CreateProfile(ctx, &githubv1beta.CreateProfileRequest{Spec: linuxSpec("ci")})
	require.NoError(t, err)

	dup := linuxSpec("ci")
	dup.CustomRunnerImageSpec = &githubv1beta.CustomRunnerImageSpec{DockerSpec: &githubv1beta.DockerBaseImageSpec{DockerfileContent: "FROM scratch"}}
	_, err = cli.CreateProfile(ctx, &githubv1beta.CreateProfileRequest{Spec: dup})
	requireStatus(t, err, codes.FailedPrecondition, "profile with same tag already exists")

	created, err := cli.CreateProfile(ctx, &githubv1beta.CreateProfileRequest{Spec: linuxSpec("ci-2")})
	require.NoError(t, err)
	assert.Equal(t, "ghpf_id000002", created.GetProfile().GetProfileId())
}

func TestProfileValidation(t *testing.T) {
	ctx := context.Background()
	cli := githubClient(t, newTestServer(t))

	spec := func(mut func(*githubv1beta.RunnerProfileSpec)) *githubv1beta.RunnerProfileSpec {
		s := linuxSpec("p")
		mut(s)
		return s
	}

	for _, tc := range []struct {
		name string
		spec *githubv1beta.RunnerProfileSpec
		msg  string
	}{
		{"empty tag", spec(func(s *githubv1beta.RunnerProfileSpec) { s.Tag = "" }), `profile label is invalid, it must match regex "[a-z0-9-]+"`},
		{"bad tag", spec(func(s *githubv1beta.RunnerProfileSpec) { s.Tag = "Foo" }), "profile label is invalid"},
		{"long tag", spec(func(s *githubv1beta.RunnerProfileSpec) { s.Tag = strings.Repeat("a", 64) }), "profile label is too long, max length allowed is 64"},
		{"double prefix", spec(func(s *githubv1beta.RunnerProfileSpec) { s.Tag = "a-namespace-profile-b" }), `profile tag is invalid, it cannot contain the prefix "namespace-profile"`},
		{"long description", spec(func(s *githubv1beta.RunnerProfileSpec) { s.Description = strings.Repeat("a", 257) }), "profile description is too long"},
		{"no shape", spec(func(s *githubv1beta.RunnerProfileSpec) { s.InstanceShape = nil }), "invalid machine architecture, supported: [arm64 amd64]"},
		{"uppercase arch", spec(func(s *githubv1beta.RunnerProfileSpec) { s.InstanceShape.MachineArch = "AMD64" }), "invalid machine architecture, supported: [arm64 amd64]"},
		{"bad os", spec(func(s *githubv1beta.RunnerProfileSpec) { s.Os = "debian" }), "invalid profile OS, supported: [ubuntu-22.04"},
		{"mac os label", spec(func(s *githubv1beta.RunnerProfileSpec) { s.InstanceShape.Os = "macos"; s.Os = "ubuntu-24.04" }), "invalid profile OS, supported: [sonoma"},
		{"memory multiple", spec(func(s *githubv1beta.RunnerProfileSpec) { s.InstanceShape.MemoryMegabytes = 1000 }), "invalid memory specification: 1000 must be a multiple of 1024"},
		{"cpu above mem", spec(func(s *githubv1beta.RunnerProfileSpec) { s.InstanceShape.VirtualCpu = 16 }), "invalid cpu/mem 16/8, memory must be higher than cpu"},
		{"bad cpu", spec(func(s *githubv1beta.RunnerProfileSpec) { s.InstanceShape.VirtualCpu = 6 }), "invalid cpu/mem 6/8 expected in range"},
		{"local cache without volume", spec(func(s *githubv1beta.RunnerProfileSpec) { s.BuilderMode = githubv1beta.BuilderMode_USE_LOCAL_CACHE }), "local build caching requires a profile cache to be enabled"},
		{"small cache", spec(func(s *githubv1beta.RunnerProfileSpec) {
			s.CacheVolumeSettings = []*githubv1beta.CacheVolumeSettings{{VolumeSizeGb: 10}}
		}), "cache volume size is too small, minimum required is 20 GB"},
		{"mac container cache", spec(func(s *githubv1beta.RunnerProfileSpec) {
			s.Os = "sequoia"
			s.InstanceShape = &computev1beta.InstanceShape{Os: "macos", MachineArch: "arm64", VirtualCpu: 6, MemoryMegabytes: 14 * 1024}
			s.CacheVolumeSettings = []*githubv1beta.CacheVolumeSettings{{VolumeSizeGb: 50, BundledContainerCache: true}}
		}), "container caching is not supported on macOS runner profiles"},
		{"empty custom image", spec(func(s *githubv1beta.RunnerProfileSpec) {
			s.CustomRunnerImageSpec = &githubv1beta.CustomRunnerImageSpec{}
		}), "custom runner image spec is empty"},
		{"allow list without mode", spec(func(s *githubv1beta.RunnerProfileSpec) {
			s.NetworkPolicy = &githubv1beta.NetworkPolicy{EgressDomainAllowList: []string{"a.com"}}
		}), "egress_domain_allow_list must be empty unless egress policy is DOMAIN_ALLOW_LIST"},
		{"tag mode without tag", spec(func(s *githubv1beta.RunnerProfileSpec) {
			s.NetworkPolicy = &githubv1beta.NetworkPolicy{Egress: githubv1beta.NetworkPolicy_EGRESS_POLICY_TAG}
		}), "egress_policy_tag must be set when egress policy is TAG"},
		{"missing egress policy", spec(func(s *githubv1beta.RunnerProfileSpec) {
			s.NetworkPolicy = &githubv1beta.NetworkPolicy{Egress: githubv1beta.NetworkPolicy_EGRESS_POLICY_TAG, EgressPolicyTag: "nope"}
		}), `egress policy tag "nope" does not reference an existing policy`},
		{"swap too large", spec(func(s *githubv1beta.RunnerProfileSpec) { s.SwapSizeMb = 20000 }), "swap_size_mb (20000) must be at most twice the instance memory (8192 MB)"},
		{"permissions without custom", spec(func(s *githubv1beta.RunnerProfileSpec) {
			s.CustomPermissions = []*iamv1beta.Permission{{ResourceType: "builder", ResourceId: "*", Actions: []string{"access"}}}
		}), "custom_permissions must be empty unless access_level is CUSTOM"},
		{"custom remote builders", spec(func(s *githubv1beta.RunnerProfileSpec) {
			s.AccessLevel = githubv1beta.AccessLevel_ACCESS_LEVEL_CUSTOM
			s.BuilderMode = githubv1beta.BuilderMode_USE_REMOTE_BUILDER
			s.CustomPermissions = []*iamv1beta.Permission{{ResourceType: "builder", ResourceId: "*", Actions: []string{"access"}}}
		}), "remote builders require builder/*:access and tenant:get"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := cli.CreateProfile(ctx, &githubv1beta.CreateProfileRequest{Spec: tc.spec})
			requireStatus(t, err, codes.InvalidArgument, tc.msg)
		})
	}
}

func TestProfileImageBuilds(t *testing.T) {
	ctx := context.Background()
	srv := newTestServer(t, sequentialIDs(), WithImageBuilds(ImageBuildsSucceed(2)))
	cli := githubClient(t, srv)

	spec := linuxSpec("img")
	spec.CustomRunnerImageSpec = &githubv1beta.CustomRunnerImageSpec{
		UbuntuSpec: &githubv1beta.UbuntuBaseImageSpec{AptPackage: []string{"jq", "curl"}},
		DockerSpec: &githubv1beta.DockerBaseImageSpec{DockerfileContent: "FROM base\n"},
	}

	created, err := cli.CreateProfile(ctx, &githubv1beta.CreateProfileRequest{Spec: spec})
	require.NoError(t, err)
	id := created.GetProfile().GetProfileId()

	images := created.GetProfile().GetStatus().GetCustomRunnerImage()
	require.Len(t, images, 1)
	assert.Equal(t, githubv1beta.CustomRunnerImageStatus_BUILDING, images[0].GetImageStatus().GetStatus())
	assert.Equal(t, "nscr.io/tenant-apitest/githubrunner/namespace-profile-img:v1", images[0].GetImageStatus().GetImageRef())
	assert.True(t, images[0].GetImageStatus().GetBuiltAt().AsTime().Equal(time.Time{}))
	assert.Equal(t, []string{"jq", "curl"}, created.GetProfile().GetSpec().GetCustomRunnerImageSpec().GetUbuntuSpec().GetAptPackage())
	assert.Equal(t, "FROM base\n", created.GetProfile().GetSpec().GetCustomRunnerImageSpec().GetDockerSpec().GetDockerfileContent())

	latest := func() *githubv1beta.CustomRunnerImageStatus {
		list, err := cli.ListProfiles(ctx, &emptypb.Empty{})
		require.NoError(t, err)
		for _, p := range list.GetProfiles() {
			if p.GetProfileId() == id {
				imgs := p.GetStatus().GetCustomRunnerImage()
				return imgs[len(imgs)-1].GetImageStatus()
			}
		}
		t.Fatalf("profile %s not listed", id)
		return nil
	}

	assert.Equal(t, githubv1beta.CustomRunnerImageStatus_BUILDING, latest().GetStatus())
	assert.Equal(t, githubv1beta.CustomRunnerImageStatus_READY, latest().GetStatus())

	// Reordering apt packages does not rebuild.
	spec.CustomRunnerImageSpec.UbuntuSpec.AptPackage = []string{"curl", "jq"}
	upd, err := cli.UpdateProfile(ctx, &githubv1beta.UpdateProfileRequest{ProfileId: id, Spec: spec})
	require.NoError(t, err)
	assert.Len(t, upd.GetProfile().GetStatus().GetCustomRunnerImage(), 1)

	// Changing the Dockerfile rebuilds.
	spec.CustomRunnerImageSpec.DockerSpec.DockerfileContent = "FROM base\nRUN true\n"
	upd, err = cli.UpdateProfile(ctx, &githubv1beta.UpdateProfileRequest{ProfileId: id, Spec: spec})
	require.NoError(t, err)
	imgs := upd.GetProfile().GetStatus().GetCustomRunnerImage()
	require.Len(t, imgs, 2)
	assert.Equal(t, "nscr.io/tenant-apitest/githubrunner/namespace-profile-img:v3", imgs[1].GetImageStatus().GetImageRef())

	rebuilt, err := cli.RebuildProfileImage(ctx, &githubv1beta.RebuildProfileImageRequest{ProfileId: id})
	require.NoError(t, err)
	assert.Len(t, rebuilt.GetStatus().GetCustomRunnerImage(), 3)

	require.NoError(t, srv.Profiles.SetImageStatus(id, githubv1beta.CustomRunnerImageStatus_FAILED, "apt failed"))
	got, ok := srv.Profiles.Get(id)
	require.True(t, ok)
	last := got.GetStatus().GetCustomRunnerImage()[2].GetImageStatus()
	assert.Equal(t, githubv1beta.CustomRunnerImageStatus_FAILED, last.GetStatus())
	assert.Equal(t, "apt failed", last.GetLastBuildError())
	assert.EqualValues(t, 4, got.GetVersion())

	// Removing the custom image clears the image list.
	spec.CustomRunnerImageSpec = nil
	upd, err = cli.UpdateProfile(ctx, &githubv1beta.UpdateProfileRequest{ProfileId: id, Spec: spec})
	require.NoError(t, err)
	assert.Empty(t, upd.GetProfile().GetStatus().GetCustomRunnerImage())
	assert.Nil(t, upd.GetProfile().GetSpec().GetCustomRunnerImageSpec())

	_, err = cli.RebuildProfileImage(ctx, &githubv1beta.RebuildProfileImageRequest{ProfileId: id})
	requireStatus(t, err, codes.FailedPrecondition, "profile does not have a custom image to rebuild")
}

func TestImageBuildFailure(t *testing.T) {
	ctx := context.Background()
	srv := newTestServer(t, WithImageBuilds(ImageBuildsFail(1, "boom")))
	cli := githubClient(t, srv)

	spec := linuxSpec("img")
	spec.CustomRunnerImageSpec = &githubv1beta.CustomRunnerImageSpec{DockerSpec: &githubv1beta.DockerBaseImageSpec{DockerfileContent: "FROM base\n"}}
	created, err := cli.CreateProfile(ctx, &githubv1beta.CreateProfileRequest{Spec: spec})
	require.NoError(t, err)

	_, err = cli.ListProfiles(ctx, &emptypb.Empty{})
	require.NoError(t, err)

	got, _ := srv.Profiles.Get(created.GetProfile().GetProfileId())
	st := got.GetStatus().GetCustomRunnerImage()[0].GetImageStatus()
	assert.Equal(t, githubv1beta.CustomRunnerImageStatus_FAILED, st.GetStatus())
	assert.Equal(t, "boom", st.GetLastBuildError())
}

func TestProfileEgressReferences(t *testing.T) {
	ctx := context.Background()
	srv := newTestServer(t)
	profiles := githubClient(t, srv)
	egress := networkClient(t, srv)

	_, err := egress.CreateEgressPolicy(ctx, &networkv1beta.CreateEgressPolicyRequest{Policy: allowPolicy("ci", "github.com")})
	require.NoError(t, err)

	spec := linuxSpec("with-egress")
	spec.NetworkPolicy = &githubv1beta.NetworkPolicy{Egress: githubv1beta.NetworkPolicy_EGRESS_POLICY_TAG, EgressPolicyTag: "ci"}
	created, err := profiles.CreateProfile(ctx, &githubv1beta.CreateProfileRequest{Spec: spec})
	require.NoError(t, err)

	// Deletion is soft: references are not checked.
	_, err = egress.DeleteEgressPolicy(ctx, &networkv1beta.DeleteEgressPolicyRequest{Tag: "ci"})
	require.NoError(t, err)

	// A profile that references the deleted policy cannot be updated, even
	// without changing the reference, until it points elsewhere.
	_, err = profiles.UpdateProfile(ctx, &githubv1beta.UpdateProfileRequest{ProfileId: created.GetProfile().GetProfileId(), Spec: spec})
	requireStatus(t, err, codes.InvalidArgument, `egress policy "ci" was deleted at`)

	_, err = profiles.CreateProfile(ctx, &githubv1beta.CreateProfileRequest{Spec: linuxSpecWithEgress("other", "ci")})
	requireStatus(t, err, codes.InvalidArgument, `egress policy "ci" was deleted at`)

	_, err = profiles.CreateProfile(ctx, &githubv1beta.CreateProfileRequest{Spec: linuxSpecWithEgress("other", "never")})
	requireStatus(t, err, codes.InvalidArgument, `egress policy tag "never" does not reference an existing policy`)

	// Like production, a deleted reference is reported before any other
	// validation, and an unknown one as part of the spec validation, both
	// ahead of the duplicate tag check.
	invalid := linuxSpecWithEgress("with-egress", "ci")
	invalid.Description = strings.Repeat("x", maxProfileDescriptionLength+1)
	_, err = profiles.CreateProfile(ctx, &githubv1beta.CreateProfileRequest{Spec: invalid})
	requireStatus(t, err, codes.InvalidArgument, `egress policy "ci" was deleted at`)

	_, err = profiles.CreateProfile(ctx, &githubv1beta.CreateProfileRequest{Spec: linuxSpecWithEgress("with-egress", "never")})
	requireStatus(t, err, codes.InvalidArgument, `egress policy tag "never" does not reference an existing policy`)

	// Re-creating the policy makes the reference valid again.
	_, err = egress.CreateEgressPolicy(ctx, &networkv1beta.CreateEgressPolicyRequest{Policy: allowPolicy("ci", "github.com")})
	require.NoError(t, err)
	_, err = profiles.UpdateProfile(ctx, &githubv1beta.UpdateProfileRequest{ProfileId: created.GetProfile().GetProfileId(), Spec: spec})
	require.NoError(t, err)
}

func linuxSpecWithEgress(tag, egressTag string) *githubv1beta.RunnerProfileSpec {
	spec := linuxSpec(tag)
	spec.NetworkPolicy = &githubv1beta.NetworkPolicy{Egress: githubv1beta.NetworkPolicy_EGRESS_POLICY_TAG, EgressPolicyTag: egressTag}
	return spec
}

func TestRequiredToken(t *testing.T) {
	ctx := context.Background()
	srv := newTestServer(t, WithRequiredToken("secret"))

	anon, err := srv.GitHubClient(ctx)
	require.NoError(t, err)
	defer anon.Close()
	_, err = anon.Profiles.ListProfiles(ctx, &emptypb.Empty{})
	requireStatus(t, err, codes.Unauthenticated, "bearer token")

	authed, err := srv.GitHubClient(ctx, WithClientToken("secret"))
	require.NoError(t, err)
	defer authed.Close()
	_, err = authed.Profiles.ListProfiles(ctx, &emptypb.Empty{})
	require.NoError(t, err)
}

func TestTLSServer(t *testing.T) {
	ctx := context.Background()
	srv, err := NewTLSServer()
	require.NoError(t, err)
	defer srv.Close()

	assert.True(t, strings.HasPrefix(srv.Endpoint(), "127.0.0.1:"))

	cli, err := srv.NetworkClient(ctx)
	require.NoError(t, err)
	defer cli.Close()

	_, err = cli.EgressPolicies.ListEgressPolicies(ctx, &networkv1beta.ListEgressPoliciesRequest{})
	require.NoError(t, err)
}

func TestEgressPolicyPropagationDelay(t *testing.T) {
	ctx := context.Background()
	clock, now := fixedClock()
	cfg := DefaultConfig()
	cfg.EgressPolicyPropagationDelay = 30 * time.Second
	srv := newTestServer(t, clock, WithConfig(cfg))
	profiles := githubClient(t, srv)
	egress := networkClient(t, srv)

	_, err := egress.CreateEgressPolicy(ctx, &networkv1beta.CreateEgressPolicyRequest{Policy: allowPolicy("fresh", "github.com")})
	require.NoError(t, err)

	spec := linuxSpec("uses-fresh")
	spec.NetworkPolicy = &githubv1beta.NetworkPolicy{Egress: githubv1beta.NetworkPolicy_EGRESS_POLICY_TAG, EgressPolicyTag: "fresh"}

	_, err = profiles.CreateProfile(ctx, &githubv1beta.CreateProfileRequest{Spec: spec})
	requireStatus(t, err, codes.InvalidArgument, `egress policy tag "fresh" does not reference an existing policy`)

	*now = now.Add(30 * time.Second)
	_, err = profiles.CreateProfile(ctx, &githubv1beta.CreateProfileRequest{Spec: spec})
	require.NoError(t, err)

	// Like production, a policy re-created under a deleted tag is reported as
	// deleted until it propagates.
	_, err = egress.DeleteEgressPolicy(ctx, &networkv1beta.DeleteEgressPolicyRequest{Tag: "fresh"})
	require.NoError(t, err)
	_, err = egress.CreateEgressPolicy(ctx, &networkv1beta.CreateEgressPolicyRequest{Policy: allowPolicy("fresh", "github.com")})
	require.NoError(t, err)

	other := linuxSpecWithEgress("uses-fresh-2", "fresh")
	_, err = profiles.CreateProfile(ctx, &githubv1beta.CreateProfileRequest{Spec: other})
	requireStatus(t, err, codes.InvalidArgument, `egress policy "fresh" was deleted at`)

	*now = now.Add(30 * time.Second)
	_, err = profiles.CreateProfile(ctx, &githubv1beta.CreateProfileRequest{Spec: other})
	require.NoError(t, err)
}
