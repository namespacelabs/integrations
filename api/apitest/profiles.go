package apitest

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
	computev1beta "namespacelabs.dev/integrations/proto/namespace/cloud/compute/v1beta"
	githubv1beta "namespacelabs.dev/integrations/proto/namespace/cloud/github/v1beta"
	iamv1beta "namespacelabs.dev/integrations/proto/namespace/cloud/iam/v1beta"
)

const (
	profilePrefix               = "namespace-profile"
	profileIDPrefix             = "ghpf"
	maxProfileLabelLength       = 64
	maxProfileDescriptionLength = 256
	maxCustomImagesKept         = 10
)

var (
	profileLabelRegex = regexp.MustCompile(`^namespace-profile-[a-z0-9-]+$`)
	idRegex           = regexp.MustCompile(`^([a-z0-9]+)_([a-z0-9]+)$`)

	supportedArch        = []string{"arm64", "amd64"}
	supportedLinuxOS     = []string{"ubuntu-22.04", "ubuntu-20.04", "ubuntu-24.04", "ubuntu-24.04-systemd", "ubuntu-26.04"}
	supportedWindowsOS   = []string{"windows-2022", "windows-2025", "windows-2025-vs2026"}
	supportedMacReleases = []string{"sonoma", "sequoia", "sequoia-stable", "tahoe", "tahoe-latest", "tahoe-slim", "tahoe-slim-latest", "tahoe-xcode-26.4.x", "tahoe-xcode-26.4.x-latest", "goldengate", "goldengate-edge"}

	// defaultProfiles are the built-in profiles every workspace gets.
	defaultProfiles = []struct{ tag, description, arch string }{
		{profilePrefix + "-default", "Default Namespace Runner Profile Label", "amd64"},
		{profilePrefix + "-default-arm64", "Default Namespace ARM64 Runner Profile Label", "arm64"},
	}
)

func isDefaultProfileTag(fullTag string) bool {
	for _, d := range defaultProfiles {
		if d.tag == fullTag {
			return true
		}
	}
	return false
}

// ImageBuildPolicy controls how the fake completes custom runner image builds.
type ImageBuildPolicy struct {
	// ReadyAfterLists is the number of ListProfiles calls after which a
	// build completes. The build completes during that call, so 1 means
	// the first List after the build started already sees it finished.
	ReadyAfterLists int
	// FailWith, if set, makes builds fail with this error instead of succeeding.
	FailWith string
	// Manual leaves builds in BUILDING until SetImageStatus is called.
	Manual bool
}

// ImageBuildsSucceed makes builds become READY on the afterLists-th ListProfiles call.
func ImageBuildsSucceed(afterLists int) ImageBuildPolicy {
	return ImageBuildPolicy{ReadyAfterLists: afterLists}
}

// ImageBuildsFail makes builds fail with msg on the afterLists-th ListProfiles call.
func ImageBuildsFail(afterLists int, msg string) ImageBuildPolicy {
	return ImageBuildPolicy{ReadyAfterLists: afterLists, FailWith: msg}
}

// ImageBuildsManual leaves builds in BUILDING until SetImageStatus is called.
func ImageBuildsManual() ImageBuildPolicy {
	return ImageBuildPolicy{Manual: true}
}

// ProfileService is an in-memory fake of namespace.cloud.github.v1beta.ProfileService.
type ProfileService struct {
	githubv1beta.UnimplementedProfileServiceServer

	ws *workspace
}

type storedImageSpec struct {
	aptPackages []string
	dockerfile  string
	arch        string // machine arch at build time
}

type storedImage struct {
	spec   storedImageSpec
	status *githubv1beta.CustomRunnerImageStatus
	lists  int // ListProfiles calls observed while building
}

type storedProfile struct {
	id        string // complete ID, e.g. ghpf_abcd1234
	spec      *githubv1beta.RunnerProfileSpec
	version   int64
	createdAt *timestamppb.Timestamp
	updatedAt *timestamppb.Timestamp
	images    []*storedImage
}

var errDefaultProfile = invalidf("default profiles cannot be created or updated")

func (p *storedProfile) egressRef() string { return egressRefOf(p.spec) }

func egressRefOf(spec *githubv1beta.RunnerProfileSpec) string {
	if np := spec.GetNetworkPolicy(); np.GetEgress() == githubv1beta.NetworkPolicy_EGRESS_POLICY_TAG {
		return np.GetEgressPolicyTag()
	}
	return ""
}

func (s *ProfileService) CreateProfile(ctx context.Context, req *githubv1beta.CreateProfileRequest) (*githubv1beta.CreateProfileResponse, error) {
	spec := publicSpecToStored(req.GetSpec())

	if isDefaultProfileTag(spec.GetTag()) {
		return nil, errDefaultProfile
	}

	s.ws.mu.Lock()
	defer s.ws.mu.Unlock()

	if err := s.ws.deletedEgressReferenceError(egressRefOf(spec)); err != nil {
		return nil, err
	}

	if err := s.ws.validateProfile(spec); err != nil {
		return nil, err
	}

	if err := s.ws.validateShape(spec.GetInstanceShape()); err != nil {
		return nil, err
	}

	if s.ws.findProfileByTag(spec.GetTag()) != nil {
		return nil, status.Error(codes.FailedPrecondition, "profile with same tag already exists")
	}

	// Only allocate IDs and start builds once the request is known to
	// succeed, so rejected requests don't consume WithIDGenerator values.
	p := s.ws.newStoredProfile(spec)
	s.ws.profiles = append(s.ws.profiles, p)

	return &githubv1beta.CreateProfileResponse{Profile: p.toPublic()}, nil
}

func (s *ProfileService) UpdateProfile(ctx context.Context, req *githubv1beta.UpdateProfileRequest) (*githubv1beta.UpdateProfileResponse, error) {
	if err := validateProfileID(req.GetProfileId()); err != nil {
		return nil, err
	}

	// Unlike CreateProfile, production does not reject default profile
	// tags here: default profiles can be updated, and renamed to.
	spec := publicSpecToStored(req.GetSpec())

	s.ws.mu.Lock()
	defer s.ws.mu.Unlock()

	if err := s.ws.deletedEgressReferenceError(egressRefOf(spec)); err != nil {
		return nil, err
	}

	if err := s.ws.validateProfile(spec); err != nil {
		return nil, err
	}

	old := s.ws.findProfileByID(req.GetProfileId())
	if old == nil {
		return nil, status.Error(codes.NotFound, "failed to find profile; nothing matched")
	}

	if req.GetUpdateVersion() > 0 && old.version != 0 && old.version != req.GetUpdateVersion() {
		return nil, status.Error(codes.FailedPrecondition, "version did not match")
	}

	if spec.GetTag() != old.spec.GetTag() && s.ws.findProfileByTag(spec.GetTag()) != nil {
		return nil, status.Error(codes.FailedPrecondition, "profile with same tag already exists")
	}

	if err := s.ws.validateShape(spec.GetInstanceShape()); err != nil {
		return nil, err
	}

	updated := &storedProfile{
		id:        old.id,
		spec:      normalizeStoredSpec(spec),
		version:   old.version + 1,
		createdAt: old.createdAt,
		updatedAt: s.ws.timestamp(),
	}

	if newImg := imageSpecOf(spec); newImg != nil {
		updated.images = old.images
		var oldSpec storedImageSpec
		if latest := old.latestImage(); latest != nil {
			oldSpec = latest.spec
		}
		if needsNewBuild(oldSpec, *newImg) {
			updated.images = appendImage(updated.images, s.ws.startBuild(updated, *newImg))
		}
	}

	*old = *updated

	return &githubv1beta.UpdateProfileResponse{Profile: old.toPublic()}, nil
}

func (s *ProfileService) ListProfiles(ctx context.Context, _ *emptypb.Empty) (*githubv1beta.ListProfilesResponse, error) {
	s.ws.mu.Lock()
	defer s.ws.mu.Unlock()

	s.ws.ensureDefaultProfiles()
	s.ws.advanceBuilds()

	resp := &githubv1beta.ListProfilesResponse{}
	for _, p := range s.ws.profiles {
		resp.Profiles = append(resp.Profiles, p.toPublic())
	}
	return resp, nil
}

func (s *ProfileService) DeleteProfile(ctx context.Context, req *githubv1beta.DeleteProfileRequest) (*emptypb.Empty, error) {
	if err := validateProfileID(req.GetProfileId()); err != nil {
		return nil, err
	}

	s.ws.mu.Lock()
	defer s.ws.mu.Unlock()

	// Production looks the profile up through ListProfiles, which also
	// creates any missing default profiles.
	s.ws.ensureDefaultProfiles()

	idx := slices.IndexFunc(s.ws.profiles, func(p *storedProfile) bool { return p.id == req.GetProfileId() })
	if idx < 0 {
		return nil, status.Error(codes.NotFound, "profile not found")
	}

	s.ws.profiles = slices.Delete(s.ws.profiles, idx, idx+1)
	return &emptypb.Empty{}, nil
}

func (s *ProfileService) RebuildProfileImage(ctx context.Context, req *githubv1beta.RebuildProfileImageRequest) (*githubv1beta.RebuildProfileImageResponse, error) {
	if err := validateProfileID(req.GetProfileId()); err != nil {
		return nil, err
	}

	s.ws.mu.Lock()
	defer s.ws.mu.Unlock()

	p := s.ws.findProfileByID(req.GetProfileId())
	if p == nil {
		return nil, status.Error(codes.NotFound, "failed to find profile")
	}

	latest := p.latestImage()
	if latest == nil {
		return nil, status.Error(codes.FailedPrecondition, "profile does not have a custom image to rebuild")
	}

	p.version++
	p.updatedAt = s.ws.timestamp()
	p.images = appendImage(p.images, s.ws.startBuild(p, latest.spec))

	return &githubv1beta.RebuildProfileImageResponse{Status: p.toPublic().GetStatus()}, nil
}

// Put creates a profile directly from spec, bypassing validation, and
// returns its ID. Custom image builds start as they would for CreateProfile.
func (s *ProfileService) Put(spec *githubv1beta.RunnerProfileSpec) string {
	s.ws.mu.Lock()
	defer s.ws.mu.Unlock()

	p := s.ws.newStoredProfile(publicSpecToStored(spec))
	s.ws.profiles = append(s.ws.profiles, p)
	return p.id
}

// Get returns the profile as ListProfiles would return it, without side effects.
func (s *ProfileService) Get(profileID string) (*githubv1beta.RunnerProfileWithStatus, bool) {
	s.ws.mu.Lock()
	defer s.ws.mu.Unlock()

	if p := s.ws.findProfileByID(profileID); p != nil {
		return p.toPublic(), true
	}
	return nil, false
}

// List returns all profiles as ListProfiles would return them, without side
// effects: default profiles are not created and builds do not advance.
func (s *ProfileService) List() []*githubv1beta.RunnerProfileWithStatus {
	s.ws.mu.Lock()
	defer s.ws.mu.Unlock()

	var out []*githubv1beta.RunnerProfileWithStatus
	for _, p := range s.ws.profiles {
		out = append(out, p.toPublic())
	}
	return out
}

// SetImageStatus sets the status of the profile's latest custom image build.
// For FAILED, buildErr is reported as last_build_error.
func (s *ProfileService) SetImageStatus(profileID string, st githubv1beta.CustomRunnerImageStatus_Status, buildErr string) error {
	s.ws.mu.Lock()
	defer s.ws.mu.Unlock()

	p := s.ws.findProfileByID(profileID)
	if p == nil {
		return status.Errorf(codes.NotFound, "profile %q not found", profileID)
	}

	latest := p.latestImage()
	if latest == nil {
		return status.Errorf(codes.FailedPrecondition, "profile %q has no custom image", profileID)
	}

	s.ws.setImageStatus(p, latest, st, buildErr)
	return nil
}

// Reset removes all profiles. Default profiles are created again on the next ListProfiles.
func (s *ProfileService) Reset() {
	s.ws.mu.Lock()
	defer s.ws.mu.Unlock()
	s.ws.profiles = nil
}

func (w *workspace) timestamp() *timestamppb.Timestamp {
	return timestamppb.New(w.now())
}

// newStoredProfile builds a new version-1 profile from a stored-form spec and
// starts its custom image build, if any. It does not add it to the workspace.
func (w *workspace) newStoredProfile(spec *githubv1beta.RunnerProfileSpec) *storedProfile {
	p := &storedProfile{
		id:        profileIDPrefix + "_" + w.newID(),
		spec:      normalizeStoredSpec(spec),
		version:   1,
		createdAt: w.timestamp(),
	}
	if img := imageSpecOf(spec); img != nil {
		p.images = []*storedImage{w.startBuild(p, *img)}
	}
	return p
}

func (w *workspace) findProfileByID(id string) *storedProfile {
	for _, p := range w.profiles {
		if p.id == id {
			return p
		}
	}
	return nil
}

func (w *workspace) findProfileByTag(fullTag string) *storedProfile {
	for _, p := range w.profiles {
		if p.spec.GetTag() == fullTag {
			return p
		}
	}
	return nil
}

// egressVisibleToProfiles reports whether runner profile validation can see
// the egress policy tag. Production checks the tag against a cached copy of
// the workspace policy, which may not include a policy created moments ago
// (see Config.EgressPolicyPropagationDelay).
func (w *workspace) egressVisibleToProfiles(tag string) bool {
	ep := w.findEgress(tag)
	return ep != nil && w.now().Sub(ep.createdAt) >= w.cfg.EgressPolicyPropagationDelay
}

// deletedEgressReferenceError mirrors production's validateTenantRunnerProfile:
// before any other validation, a tag that runner profile validation cannot see
// is reported as deleted if it ever was, even if it has since been re-created.
// It returns nil otherwise, leaving unknown tags to validateProfile.
func (w *workspace) deletedEgressReferenceError(tag string) error {
	if tag == "" || w.egressVisibleToProfiles(tag) {
		return nil
	}
	return w.egressDeletedError(tag, codes.InvalidArgument)
}

func (w *workspace) ensureDefaultProfiles() {
	if w.cfg.DisableDefaultProfiles {
		return
	}

	// Mirrors production's ensureDefaultProfilesForTenant: walk the defaults
	// in order, creating missing ones, and stop at the first one that
	// exists. So a deleted "default" comes back, but a deleted
	// "default-arm64" only does if "default" is gone too. Defaults are
	// stored without normalization, a version or a creation time.
	for _, d := range defaultProfiles {
		if w.findProfileByTag(d.tag) != nil {
			return
		}
		w.profiles = append(w.profiles, &storedProfile{
			id: profileIDPrefix + "_" + w.newID(),
			spec: &githubv1beta.RunnerProfileSpec{
				Tag:         d.tag,
				Description: d.description,
				Os:          "ubuntu-22.04",
				InstanceShape: &computev1beta.InstanceShape{
					VirtualCpu:      4,
					MemoryMegabytes: 16 * 1024,
					MachineArch:     d.arch,
				},
				BuilderMode: githubv1beta.BuilderMode_NO_CACHING,
			},
		})
	}
}

func (w *workspace) startBuild(p *storedProfile, spec storedImageSpec) *storedImage {
	return &storedImage{
		spec: spec,
		status: &githubv1beta.CustomRunnerImageStatus{
			ImageRef:       fmt.Sprintf("%s/%s/githubrunner/%s:v%d", w.cfg.Registry, w.cfg.TenantID, p.spec.GetTag(), p.version),
			BuildRef:       strings.ToLower(w.newID() + w.newID()),
			Status:         githubv1beta.CustomRunnerImageStatus_BUILDING,
			StartedBuildAt: w.timestamp(),
		},
	}
}

func (w *workspace) advanceBuilds() {
	if w.imageBuilds.Manual {
		return
	}

	for _, p := range w.profiles {
		for _, img := range p.images {
			if img.status.GetStatus() != githubv1beta.CustomRunnerImageStatus_BUILDING {
				continue
			}
			img.lists++
			if img.lists < w.imageBuilds.ReadyAfterLists {
				continue
			}
			if w.imageBuilds.FailWith != "" {
				w.setImageStatus(p, img, githubv1beta.CustomRunnerImageStatus_FAILED, w.imageBuilds.FailWith)
			} else {
				w.setImageStatus(p, img, githubv1beta.CustomRunnerImageStatus_READY, "")
			}
		}
	}
}

func (w *workspace) setImageStatus(p *storedProfile, img *storedImage, st githubv1beta.CustomRunnerImageStatus_Status, buildErr string) {
	now := w.timestamp()
	img.status.Status = st
	switch st {
	case githubv1beta.CustomRunnerImageStatus_READY:
		img.status.BuiltAt = now
	case githubv1beta.CustomRunnerImageStatus_FAILED:
		img.status.LastErrorAt = now
		img.status.LastBuildError = buildErr
	}
	p.updatedAt = now
}

func (p *storedProfile) latestImage() *storedImage {
	if len(p.images) == 0 {
		return nil
	}
	return p.images[len(p.images)-1]
}

func appendImage(images []*storedImage, img *storedImage) []*storedImage {
	images = append(slices.Clone(images), img)
	if len(images) > maxCustomImagesKept {
		images = images[len(images)-maxCustomImagesKept:]
	}
	return images
}

// toPublic renders the profile the way the public API returns it.
func (p *storedProfile) toPublic() *githubv1beta.RunnerProfileWithStatus {
	spec := proto.CloneOf(p.spec)
	spec.Tag = strings.TrimPrefix(spec.GetTag(), profilePrefix+"-")
	spec.CustomRunnerImageSpec = nil

	st := &githubv1beta.RunnerProfileStatus{CustomRunnerImage: []*githubv1beta.CustomRunnerImage{}}
	for _, img := range p.images {
		imgStatus := proto.CloneOf(img.status)
		if imgStatus.BuiltAt == nil {
			imgStatus.BuiltAt = timestamppb.New(time.Time{})
		}
		if imgStatus.LastErrorAt == nil {
			imgStatus.LastErrorAt = timestamppb.New(time.Time{})
		}
		st.CustomRunnerImage = append(st.CustomRunnerImage, &githubv1beta.CustomRunnerImage{
			ImageSpec:   img.spec.toPublic(),
			ImageStatus: imgStatus,
		})
	}

	if latest := p.latestImage(); latest != nil {
		spec.CustomRunnerImageSpec = latest.spec.toPublic()
	}

	return &githubv1beta.RunnerProfileWithStatus{
		ProfileId: p.id,
		Spec:      spec,
		Version:   p.version,
		CreatedAt: proto.CloneOf(p.createdAt),
		UpdatedAt: proto.CloneOf(p.updatedAt),
		Status:    st,
	}
}

func (s storedImageSpec) toPublic() *githubv1beta.CustomRunnerImageSpec {
	out := &githubv1beta.CustomRunnerImageSpec{}
	if len(s.aptPackages) > 0 {
		out.UbuntuSpec = &githubv1beta.UbuntuBaseImageSpec{AptPackage: slices.Clone(s.aptPackages)}
	}
	if s.dockerfile != "" {
		out.DockerSpec = &githubv1beta.DockerBaseImageSpec{DockerfileContent: s.dockerfile}
	}
	return out
}

// publicSpecToStored applies the public API's request conversion: the tag
// gets its "namespace-profile-" prefix.
func publicSpecToStored(spec *githubv1beta.RunnerProfileSpec) *githubv1beta.RunnerProfileSpec {
	out := proto.CloneOf(spec)
	if out == nil {
		out = &githubv1beta.RunnerProfileSpec{}
	}
	if out.Tag != "" && !strings.HasPrefix(out.Tag, profilePrefix+"-") {
		out.Tag = profilePrefix + "-" + out.Tag
	}
	return out
}

// imageSpecOf returns the custom image spec the way production stores it:
// apt packages and Dockerfile in a single spec. It returns nil if the
// profile has no custom image, or if the spec has nothing to build.
func imageSpecOf(spec *githubv1beta.RunnerProfileSpec) *storedImageSpec {
	img := spec.GetCustomRunnerImageSpec()
	if img == nil {
		return nil
	}
	s := storedImageSpec{
		aptPackages: slices.Clone(img.GetUbuntuSpec().GetAptPackage()),
		dockerfile:  img.GetDockerSpec().GetDockerfileContent(),
		arch:        spec.GetInstanceShape().GetMachineArch(),
	}
	if len(s.aptPackages) == 0 && s.dockerfile == "" {
		return nil
	}
	return &s
}

// normalizeStoredSpec applies the defaults and normalization production
// applies when storing a profile.
func normalizeStoredSpec(spec *githubv1beta.RunnerProfileSpec) *githubv1beta.RunnerProfileSpec {
	out := proto.CloneOf(spec)

	switch out.GetBuilderMode() {
	case githubv1beta.BuilderMode_USE_REMOTE_BUILDER, githubv1beta.BuilderMode_USE_LOCAL_CACHE:
	default:
		out.BuilderMode = githubv1beta.BuilderMode_NO_CACHING
	}

	if shape := out.GetInstanceShape(); shape != nil {
		shape.Os = strings.ToLower(shape.Os)
		if shape.Os == "" {
			shape.Os = "linux"
		}
		shape.MachineArch = strings.ToLower(shape.MachineArch)
	}

	if out.SwapSizeMb < 0 {
		out.SwapSizeMb = 0
	}

	return out
}

func needsNewBuild(old, new storedImageSpec) bool {
	if len(new.aptPackages) > 0 && old.arch != new.arch {
		return true
	}

	if len(old.aptPackages) != len(new.aptPackages) {
		return true
	}

	set := map[string]bool{}
	for _, pkg := range old.aptPackages {
		set[pkg] = true
	}
	for _, pkg := range new.aptPackages {
		if !set[pkg] {
			return true
		}
		delete(set, pkg)
	}
	if len(set) != 0 {
		return true
	}

	return old.dockerfile != new.dockerfile
}

func validateProfileID(id string) error {
	m := idRegex.FindStringSubmatch(id)
	if m == nil {
		return invalidf("invalid profile ID")
	}
	if m[1] != profileIDPrefix {
		return invalidf("invalid profile ID prefix")
	}
	return nil
}

// validateProfile mirrors production's runner profile validation, in the same order.
// spec.Tag must already carry the "namespace-profile-" prefix.
func (w *workspace) validateProfile(spec *githubv1beta.RunnerProfileSpec) error {
	if err := validateCustomPermissions(spec); err != nil {
		return err
	}

	if len(spec.GetTag())-len(profilePrefix) > maxProfileLabelLength {
		return invalidf("profile label is too long, max length allowed is %d", maxProfileLabelLength)
	}

	if len(spec.GetDescription()) > maxProfileDescriptionLength {
		return invalidf("profile description is too long, max length allowed is %d", maxProfileDescriptionLength)
	}

	if !profileLabelRegex.MatchString(spec.GetTag()) {
		return invalidf("profile label is invalid, it must match regex %q", "[a-z0-9-]+")
	}

	if strings.Count(spec.GetTag(), profilePrefix) > 1 {
		return invalidf("profile tag is invalid, it cannot contain the prefix %q", profilePrefix)
	}

	// Production compares the shape OS as sent, without lowercasing it, even
	// though shape validation lowercases it. Keep the raw value.
	shapeOS := spec.GetInstanceShape().GetOs()

	if !slices.Contains(supportedArch, spec.GetInstanceShape().GetMachineArch()) {
		return invalidf("invalid machine architecture, supported: %v", supportedArch)
	}

	supportedOS := supportedLinuxOS
	switch shapeOS {
	case "macos":
		supportedOS = supportedMacReleases
	case "windows":
		supportedOS = supportedWindowsOS
	}
	if !slices.Contains(supportedOS, spec.GetOs()) {
		return invalidf("invalid profile OS, supported: %v", supportedOS)
	}

	if spec.GetBuilderMode() == githubv1beta.BuilderMode_USE_LOCAL_CACHE && len(spec.GetCacheVolumeSettings()) == 0 {
		return invalidf("local build caching requires a profile cache to be enabled")
	}

	for _, osName := range []struct{ shapeOS, label string }{{"macos", "macOS"}, {"windows", "Windows"}} {
		if shapeOS != osName.shapeOS {
			continue
		}
		for _, c := range spec.GetCacheVolumeSettings() {
			if c.GetBundledContainerCache() {
				return invalidf("container caching is not supported on %s runner profiles", osName.label)
			}
			if c.GetBundledBuildkitCache() {
				return invalidf("buildkit caching is not supported on %s runner profiles", osName.label)
			}
		}
	}

	for _, c := range spec.GetCacheVolumeSettings() {
		if c.GetVolumeSizeGb() < w.cfg.MinCacheVolumeSizeGB {
			return invalidf("cache volume size is too small, minimum required is %d GB", w.cfg.MinCacheVolumeSizeGB)
		}
		if int64(c.GetVolumeSizeGb())*1024 > w.cfg.MaxVolumeSizeMB {
			return invalidf("cache volume size is too big")
		}
		if int64(c.GetVolumeSizeGb()+c.GetVolumeReservedSizeGb())*1024 > w.cfg.MaxVolumeSizeMB {
			return invalidf("cache volume size is too big")
		}
	}

	if spec.GetCustomRunnerImageSpec() != nil && imageSpecOf(spec) == nil {
		return invalidf("custom runner image spec is empty")
	}

	if np := spec.GetNetworkPolicy(); np != nil {
		const (
			allowList = githubv1beta.NetworkPolicy_EGRESS_POLICY_DOMAIN_ALLOW_LIST
			byTag     = githubv1beta.NetworkPolicy_EGRESS_POLICY_TAG
		)

		if np.GetEgress() != allowList && len(np.GetEgressDomainAllowList()) > 0 {
			return invalidf("egress_domain_allow_list must be empty unless egress policy is DOMAIN_ALLOW_LIST")
		}
		if err := validateDomainAllowlist(np.GetEgressDomainAllowList()); err != nil {
			return invalidf("invalid egress domain allow list: %v", err)
		}
		if np.GetEgress() != allowList && np.GetAdvisory() {
			return invalidf("advisory must be false unless egress policy is DOMAIN_ALLOW_LIST")
		}
		if np.GetEgress() == allowList && shapeOS == "windows" {
			return invalidf("egress domain allow list is only supported on Linux and macOS runners")
		}
		if np.GetEgress() != byTag && np.GetEgressPolicyTag() != "" {
			return invalidf("egress_policy_tag must be empty unless egress policy is TAG")
		}
		if np.GetEgress() == byTag && np.GetEgressPolicyTag() == "" {
			return invalidf("egress_policy_tag must be set when egress policy is TAG")
		}
		if np.GetEgress() == byTag && shapeOS == "windows" {
			return invalidf("egress_policy_tag is only supported on Linux and macOS runner profiles")
		}
		if np.GetEgress() == byTag && !w.egressVisibleToProfiles(np.GetEgressPolicyTag()) {
			return invalidf("egress policy tag %q does not reference an existing policy", np.GetEgressPolicyTag())
		}
	}

	if swap := spec.GetSwapSizeMb(); swap > 0 {
		if shapeOS != "" && shapeOS != "linux" {
			return invalidf("swap_size_mb is only supported on Linux runner profiles")
		}
		mem := spec.GetInstanceShape().GetMemoryMegabytes()
		if swap > mem*2 {
			return invalidf("swap_size_mb (%d) must be at most twice the instance memory (%d MB)", swap, mem)
		}
	}

	return nil
}

func validateCustomPermissions(spec *githubv1beta.RunnerProfileSpec) error {
	if spec.GetAccessLevel() != githubv1beta.AccessLevel_ACCESS_LEVEL_CUSTOM {
		if len(spec.GetCustomPermissions()) > 0 {
			return invalidf("custom_permissions must be empty unless access_level is CUSTOM")
		}
		return nil
	}

	for _, p := range spec.GetCustomPermissions() {
		if p.GetResourceType() == "" || p.GetResourceId() == "" || len(p.GetActions()) == 0 || slices.Contains(p.GetActions(), "") {
			return invalidf("custom permissions require a resource_type, resource_id, and non-empty actions")
		}
	}

	shapeOS := strings.ToLower(spec.GetInstanceShape().GetOs())
	switch shapeOS {
	case "", "linux", "macos", "windows":
	default:
		return invalidf("unknown OS: %q", spec.GetInstanceShape().GetOs())
	}

	// Remote builders (the USE_REMOTE_BUILDER builder mode) need builder
	// access and tenant:get. Production evaluates full permission semantics;
	// the fake accepts an exact or wildcard action on those resource types.
	if (shapeOS == "" || shapeOS == "linux") && spec.GetBuilderMode() == githubv1beta.BuilderMode_USE_REMOTE_BUILDER {
		if !hasPermission(spec.GetCustomPermissions(), "builder", "access") || !hasPermission(spec.GetCustomPermissions(), "tenant", "get") {
			return invalidf("remote builders require builder/*:access and tenant:get in effective workload permissions; grant these permissions or disable remote builders")
		}
	}

	return nil
}

func hasPermission(perms []*iamv1beta.Permission, resourceType, action string) bool {
	for _, p := range perms {
		if p.GetResourceType() != resourceType {
			continue
		}
		if slices.Contains(p.GetActions(), action) || slices.Contains(p.GetActions(), "*") {
			return true
		}
	}
	return false
}

var (
	linuxCPUs         = []int32{1, 2, 4, 8, 10, 12, 16, 32, 48, 64, 96, 128}
	windowsCPUs       = []int32{1, 2, 4, 8, 10, 12, 16, 32}
	standardMemGB     = []int32{2, 4, 8, 16, 32, 56, 64, 80, 96, 112, 128, 256, 384, 512}
	granularLinuxCPUs = []int32{1, 2, 4, 6, 8, 10, 12, 16, 24, 32, 48, 64, 96, 128}
	granularLinuxMem  = []int32{2, 4, 8, 12, 14, 16, 24, 32, 48, 56, 64, 80, 96, 112, 128, 256, 384, 512}
	macShapesByCPU    = map[int32][]int32{4: {7, 14}, 6: {14, 28}, 8: {14, 28}, 12: {28, 56}, 16: {28, 56}}
)

// validateShape mirrors production's instance shape validation.
func (w *workspace) validateShape(shape *computev1beta.InstanceShape) error {
	if shape == nil {
		return invalidf("no shape provided")
	}

	osName := strings.ToLower(shape.GetOs())
	switch osName {
	case "":
		osName = "linux"
	case "linux", "macos", "windows":
	default:
		return invalidf("unknown OS: %q", shape.GetOs())
	}

	mem := shape.GetMemoryMegabytes()
	if mem%1024 != 0 {
		return invalidf("invalid memory specification: %d must be a multiple of 1024", mem)
	}

	cpu, memGB := shape.GetVirtualCpu(), mem/1024
	if cpu > memGB {
		return invalidf("invalid cpu/mem %d/%d, memory must be higher than cpu", cpu, memGB)
	}

	if osName == "macos" {
		allowed, ok := macShapesByCPU[cpu]
		if !ok || !slices.Contains(allowed, memGB) {
			return invalidf("invalid cpu/mem %d/%d expected one of 4x7, 4x14, 6x14, 6x28, 8x14, 8x28, 12x28, 12x56, 16x28, 16x56", cpu, memGB)
		}
		if cpu == 16 && !w.cfg.MacOS16CPUShapes {
			return invalidf("16-thread Mac shapes are not available for this workspace")
		}
		return nil
	}

	cpus, mems := linuxCPUs, standardMemGB
	if osName == "windows" {
		cpus = windowsCPUs
	} else if w.cfg.GranularShapes {
		cpus, mems = granularLinuxCPUs, granularLinuxMem
	}

	if !slices.Contains(cpus, cpu) || !slices.Contains(mems, memGB) {
		return invalidf("invalid cpu/mem %d/%d expected in range (%v / %v)", cpu, memGB, cpus, mems)
	}

	return nil
}
