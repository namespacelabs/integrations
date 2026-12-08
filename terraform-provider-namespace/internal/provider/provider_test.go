package provider

import (
	"context"
	"fmt"
	"regexp"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
	"namespacelabs.dev/integrations/api/apitest"
	githubv1beta "namespacelabs.dev/integrations/proto/namespace/cloud/github/v1beta"
	networkv1beta "namespacelabs.dev/integrations/proto/namespace/cloud/network/v1beta"
)

const testToken = "nsct_test"

// newFake starts a fake Namespace API and returns provider factories wired to it.
func newFake(t *testing.T, opts ...apitest.Option) (*apitest.Server, map[string]func() (tfprotov6.ProviderServer, error)) {
	t.Helper()

	srv, err := apitest.NewServer(append([]apitest.Option{apitest.WithRequiredToken(testToken)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)

	factories := map[string]func() (tfprotov6.ProviderServer, error){
		"namespace": providerserver.NewProtocol6WithError(New("test",
			WithTokenSource(apitest.StaticToken(testToken)),
			WithEndpoint(srv.Endpoint()),
			WithDialOptions(srv.DialOptions()...),
			WithPollInterval(10*time.Millisecond),
		)()),
	}

	return srv, factories
}

func TestEgressPolicyResource(t *testing.T) {
	srv, factories := newFake(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy: func(*terraform.State) error {
			if _, _, ok := srv.EgressPolicies.Get("ci"); ok {
				return fmt.Errorf("egress policy still exists after destroy")
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: `
resource "namespace_egress_policy" "ci" {
  tag  = "ci"
  mode = "block"

  rules = [{
    op            = "allow"
    match_domains = ["github.com", "*.githubusercontent.com"]
  }]
}
`,
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("namespace_egress_policy.ci", "id", "ci"),
					resource.TestCheckResourceAttr("namespace_egress_policy.ci", "revision", "1"),
					resource.TestCheckResourceAttr("namespace_egress_policy.ci", "deep_packet_inspection", "false"),
					resource.TestCheckNoResourceAttr("namespace_egress_policy.ci", "description"),
				),
			},
			{
				Config: `
resource "namespace_egress_policy" "ci" {
  tag                    = "ci"
  description            = "CI egress"
  mode                   = "advisory"
  deep_packet_inspection = true

  rules = [
    {
      op            = "allow"
      match_domains = ["github.com"]
    },
    {
      op            = "inject"
      match_domains = ["api.example.com"]
      inject = {
        header_name = "Authorization"
        from_endpoint = {
          url = "https://tokens.example.com/issue"
          headers = [
            { name = "X-Static", value = "v" },
            { name = "X-Secret", from_secret_id = "sec_abc" },
          ]
        }
        resolution_policy = "when_stale"
      }
    },
    {
      op            = "proxy"
      match_domains = ["internal.example.com"]
      proxy         = { via_domain = "proxy.example.com:8080" }
    },
  ]
}
`,
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("namespace_egress_policy.ci", "revision", "2"),
					resource.TestCheckResourceAttr("namespace_egress_policy.ci", "rules.1.inject.from_endpoint.headers.0.value", "v"),
					resource.TestCheckResourceAttr("namespace_egress_policy.ci", "rules.1.inject.from_endpoint.headers.1.from_secret_id", "sec_abc"),
				),
			},
			{
				ResourceName:      "namespace_egress_policy.ci",
				ImportState:       true,
				ImportStateId:     "ci",
				ImportStateVerify: true,
			},
		},
	})
}

func TestEgressPolicyValidation(t *testing.T) {
	_, factories := newFake(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: `
resource "namespace_egress_policy" "bad" {
  tag  = "bad"
  mode = "block"
  rules = [{
    op            = "proxy"
    match_domains = ["a.com"]
    proxy         = { via_domain = "p.com" }
  }]
}
`,
				ExpectError: regexp.MustCompile(`proxy rules require deep_packet_inspection = true`),
			},
			{
				Config: `
resource "namespace_egress_policy" "bad" {
  tag                    = "bad"
  mode                   = "block"
  deep_packet_inspection = true
  rules = [{
    op            = "inject"
    match_domains = ["a.com"]
    inject        = { header_name = "X", value = "a", from_secret_id = "sec_a" }
  }]
}
`,
				ExpectError: regexp.MustCompile(`Set exactly one of value, from_secret_id or from_endpoint`),
			},
			{
				// Errors only the server detects are reported with its message.
				Config: `
resource "namespace_egress_policy" "bad" {
  tag  = "bad"
  mode = "block"
  rules = [{
    op            = "allow"
    match_domains = ["a.*.com"]
  }]
}
`,
				ExpectError: regexp.MustCompile(`invalid egress allowlist domain "a.\*.com"`),
			},
		},
	})
}

const profileWithImageConfig = `
resource "namespace_egress_policy" "ci" {
  tag  = "ci"
  mode = "block"
  rules = [{
    op            = "allow"
    match_domains = ["github.com"]
  }]
}

resource "namespace_runner_profile" "build" {
  tag         = "build"
  description = "Builds"
  os          = "ubuntu-24.04"

  instance_shape = {
    virtual_cpu      = 4
    memory_megabytes = 16384
    machine_arch     = "amd64"
  }

  cache_volumes = [{
    size_gb         = 50
    container_cache = true
  }]
  builder_mode = "local_cache"

  custom_image = {
    apt_packages = %s
    dockerfile   = <<-EOT
      ARG NAMESPACE_BASE_IMAGE_REF
      FROM $${NAMESPACE_BASE_IMAGE_REF}
      RUN %s
    EOT
  }

  network_policy = {
    egress            = "tag"
    egress_policy_tag = namespace_egress_policy.ci.tag
  }
}
`

func TestRunnerProfileResource(t *testing.T) {
	srv, factories := newFake(t, apitest.WithImageBuilds(apitest.ImageBuildsSucceed(3)))

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy: func(*terraform.State) error {
			for _, p := range srv.Profiles.List() {
				if p.GetSpec().GetTag() == "build" {
					return fmt.Errorf("runner profile %s still exists", p.GetProfileId())
				}
			}
			return nil
		},
		Steps: []resource.TestStep{
			{
				Config: fmt.Sprintf(profileWithImageConfig, `["jq", "curl"]`, "true"),
				Check: resource.ComposeTestCheckFunc(
					resource.TestMatchResourceAttr("namespace_runner_profile.build", "id", regexp.MustCompile(`^ghpf_`)),
					resource.TestCheckResourceAttr("namespace_runner_profile.build", "version", "1"),
					resource.TestCheckResourceAttr("namespace_runner_profile.build", "image_status", "ready"),
					resource.TestCheckResourceAttr("namespace_runner_profile.build", "image_ref", "nscr.io/tenant-apitest/githubrunner/namespace-profile-build:v1"),
					resource.TestCheckResourceAttr("namespace_runner_profile.build", "instance_shape.os", "linux"),
					resource.TestCheckResourceAttr("namespace_runner_profile.build", "wait_for_image", "true"),
					// Set when the image build finished.
					resource.TestCheckResourceAttrSet("namespace_runner_profile.build", "updated_at"),
				),
			},
			{
				// Reordering apt packages is not a change.
				Config: fmt.Sprintf(profileWithImageConfig, `["curl", "jq"]`, "true"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
			{
				Config: fmt.Sprintf(profileWithImageConfig, `["curl", "jq"]`, "echo changed"),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("namespace_runner_profile.build", "version", "2"),
					resource.TestCheckResourceAttr("namespace_runner_profile.build", "image_status", "ready"),
					resource.TestCheckResourceAttr("namespace_runner_profile.build", "image_ref", "nscr.io/tenant-apitest/githubrunner/namespace-profile-build:v2"),
				),
			},
			{
				ResourceName:            "namespace_runner_profile.build",
				ImportState:             true,
				ImportStateId:           "tag:build",
				ImportStateVerify:       true,
				ImportStateVerifyIgnore: []string{"timeouts"},
			},
		},
	})
}

func TestRunnerProfileRebuildTriggers(t *testing.T) {
	srv, factories := newFake(t)

	config := func(trigger string) string {
		return fmt.Sprintf(`
resource "namespace_runner_profile" "p" {
  tag = "p"
  os  = "ubuntu-22.04"
  instance_shape = {
    virtual_cpu      = 2
    memory_megabytes = 4096
    machine_arch     = "arm64"
  }
  custom_image     = { apt_packages = ["jq"] }
  rebuild_triggers = { base = %q }
}
`, trigger)
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: config("v1"),
				Check:  resource.TestCheckResourceAttr("namespace_runner_profile.p", "version", "1"),
			},
			{
				Config: config("v2"),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("namespace_runner_profile.p", "version", "2"),
					resource.TestCheckResourceAttr("namespace_runner_profile.p", "image_ref", "nscr.io/tenant-apitest/githubrunner/namespace-profile-p:v2"),
					func(*terraform.State) error {
						for _, p := range srv.Profiles.List() {
							if p.GetSpec().GetTag() == "p" && len(p.GetStatus().GetCustomRunnerImage()) != 2 {
								return fmt.Errorf("expected 2 image builds, got %d", len(p.GetStatus().GetCustomRunnerImage()))
							}
						}
						return nil
					},
				),
			},
		},
	})
}

func TestRunnerProfileImageBuildFailure(t *testing.T) {
	_, factories := newFake(t, apitest.WithImageBuilds(apitest.ImageBuildsFail(1, "E: Unable to locate package nope")))

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: `
resource "namespace_runner_profile" "p" {
  tag = "p"
  os  = "ubuntu-22.04"
  instance_shape = {
    virtual_cpu      = 2
    memory_megabytes = 4096
    machine_arch     = "amd64"
  }
  custom_image = { apt_packages = ["nope"] }
}
`,
				ExpectError: regexp.MustCompile(`Unable to locate package nope`),
			},
		},
	})
}

func TestRunnerProfileOutsideChange(t *testing.T) {
	srv, factories := newFake(t, apitest.WithConfig(func() apitest.Config {
		c := apitest.DefaultConfig()
		c.DisableDefaultProfiles = true
		return c
	}()))

	config := func(desc string) string {
		return fmt.Sprintf(`
resource "namespace_runner_profile" "p" {
  tag         = "p"
  description = %q
  os          = "ubuntu-22.04"
  instance_shape = {
    virtual_cpu      = 2
    memory_megabytes = 4096
    machine_arch     = "amd64"
  }
}

data "namespace_runner_profile" "p" {
  tag        = namespace_runner_profile.p.tag
  depends_on = [namespace_runner_profile.p]
}
`, desc)
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: config("one"),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttrPair("data.namespace_runner_profile.p", "id", "namespace_runner_profile.p", "id"),
					resource.TestCheckResourceAttr("data.namespace_runner_profile.p", "description", "one"),
				),
			},
			{
				// Someone edits the profile in the dashboard; Terraform detects and reverts it.
				PreConfig: func() {
					cli, err := srv.GitHubClient(context.Background(), apitest.WithClientToken(testToken))
					if err != nil {
						t.Fatal(err)
					}
					defer cli.Close()

					for _, p := range srv.Profiles.List() {
						spec := p.GetSpec()
						spec.Description = "edited"
						if _, err := cli.Profiles.UpdateProfile(context.Background(), &githubv1beta.UpdateProfileRequest{ProfileId: p.GetProfileId(), Spec: spec}); err != nil {
							t.Fatal(err)
						}
					}
				},
				Config: config("one"),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("namespace_runner_profile.p", plancheck.ResourceActionUpdate),
						plancheck.ExpectKnownValue("namespace_runner_profile.p", tfjsonpath.New("description"), knownvalue.StringExact("one")),
					},
				},
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("namespace_runner_profile.p", "description", "one"),
					resource.TestCheckResourceAttr("namespace_runner_profile.p", "version", "3"),
				),
			},
		},
	})
}

func TestDefaultProfileDataSource(t *testing.T) {
	_, factories := newFake(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: `data "namespace_runner_profile" "default" { tag = "default" }`,
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr("data.namespace_runner_profile.default", "os", "ubuntu-22.04"),
					resource.TestCheckResourceAttr("data.namespace_runner_profile.default", "virtual_cpu", "4"),
					resource.TestCheckResourceAttr("data.namespace_runner_profile.default", "machine_arch", "amd64"),
				),
			},
		},
	})
}

// A just-created egress policy can take a moment to become usable by runner
// profiles; the provider retries until it is.
func TestRunnerProfileWaitsForEgressPolicy(t *testing.T) {
	cfg := apitest.DefaultConfig()
	cfg.EgressPolicyPropagationDelay = 300 * time.Millisecond
	_, factories := newFake(t, apitest.WithConfig(cfg))

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config: egressTestPolicy + fmt.Sprintf(profileWithEgressTag, "namespace_egress_policy.ci.tag"),
				Check:  resource.TestCheckResourceAttr("namespace_runner_profile.p", "network_policy.egress_policy_tag", "ci"),
			},
		},
	})
}

const profileWithEgressTag = `
resource "namespace_runner_profile" "p" {
  tag = "p"
  os  = "ubuntu-22.04"
  instance_shape = {
    virtual_cpu      = 2
    memory_megabytes = 4096
    machine_arch     = "amd64"
  }
  network_policy = {
    egress            = "tag"
    egress_policy_tag = %s
  }
}
`

// A reference to a policy that does not exist fails right away: the provider
// only waits for policies the egress policy API knows about.
func TestRunnerProfileUnknownEgressPolicyFailsFast(t *testing.T) {
	_, factories := newFake(t)

	start := time.Now()
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config:      fmt.Sprintf(profileWithEgressTag, `"nope"`),
				ExpectError: regexp.MustCompile(`egress policy tag "nope" does not reference an existing\s+policy`),
			},
		},
	})
	if elapsed := time.Since(start); elapsed > egressPropagationTimeout/2 {
		t.Fatalf("took %s, expected the provider not to retry", elapsed)
	}
}

// A policy re-created under a deleted tag is reported as deleted until it
// propagates; the provider waits it out.
func TestRunnerProfileWaitsForRecreatedEgressPolicy(t *testing.T) {
	cfg := apitest.DefaultConfig()
	cfg.EgressPolicyPropagationDelay = 300 * time.Millisecond
	srv, factories := newFake(t, apitest.WithConfig(cfg))

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: egressTestPolicy},
			{
				PreConfig: func() {
					if err := srv.EgressPolicies.Delete("ci"); err != nil {
						t.Fatal(err)
					}
				},
				Config: egressTestPolicy + fmt.Sprintf(profileWithEgressTag, "namespace_egress_policy.ci.tag"),
				Check:  resource.TestCheckResourceAttr("namespace_runner_profile.p", "network_policy.egress_policy_tag", "ci"),
			},
		},
	})
}

const egressTestPolicy = `
resource "namespace_egress_policy" "ci" {
  tag  = "ci"
  mode = "block"
  rules = [{
    op            = "allow"
    match_domains = ["github.com"]
  }]
}
`

// A policy deleted outside Terraform is dropped from state and re-created.
func TestEgressPolicyDeletedOutsideTerraform(t *testing.T) {
	srv, factories := newFake(t)

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: egressTestPolicy},
			{
				PreConfig: func() {
					if err := srv.EgressPolicies.Delete("ci"); err != nil {
						t.Fatal(err)
					}
				},
				Config: egressTestPolicy,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction("namespace_egress_policy.ci", plancheck.ResourceActionCreate)},
				},
				Check: resource.TestCheckResourceAttr("namespace_egress_policy.ci", "revision", "1"),
			},
		},
	})
}

// Runner profiles that reference a deleted policy get a clear error.
func TestRunnerProfileReferencesDeletedEgressPolicy(t *testing.T) {
	srv, factories := newFake(t)

	srv.EgressPolicies.Put(allowOnly("ci"))
	if err := srv.EgressPolicies.Delete("ci"); err != nil {
		t.Fatal(err)
	}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config:      fmt.Sprintf(profileWithEgressTag, `"ci"`),
				ExpectError: regexp.MustCompile(`egress policy "ci" was deleted at`),
			},
		},
	})
}

func allowOnly(tag string) *networkv1beta.EgressPolicy {
	return &networkv1beta.EgressPolicy{
		Tag: tag,
		Spec: &networkv1beta.EgressPolicySpec{
			Mode: networkv1beta.EgressPolicySpec_BLOCK,
			Rules: []*networkv1beta.EgressPolicySpec_Rule{{
				Op:      networkv1beta.EgressPolicySpec_Rule_ALLOW,
				Matcher: &networkv1beta.EgressPolicySpec_Matcher{MatchDomains: []string{"github.com"}},
			}},
		},
	}
}
