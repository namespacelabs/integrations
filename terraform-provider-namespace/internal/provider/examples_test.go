package provider

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/config"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
)

// TestCompleteExample applies examples/complete against the fake API, so the
// published example keeps working.
func TestCompleteExample(t *testing.T) {
	main, err := os.ReadFile("../../examples/complete/main.tf")
	if err != nil {
		t.Fatal(err)
	}
	dockerfile, err := os.ReadFile("../../examples/complete/runner.Dockerfile")
	if err != nil {
		t.Fatal(err)
	}

	// The test harness supplies the provider, and runs outside the example's
	// directory, so drop required_providers and inline the Dockerfile.
	cfg := regexp.MustCompile(`(?s)terraform \{.*?\n\}\n`).ReplaceAllString(string(main), "")
	inlined := "<<-EOT\n" + strings.ReplaceAll(string(dockerfile), "${", "$${") + "EOT"
	cfg = strings.ReplaceAll(cfg, `file("${path.module}/runner.Dockerfile")`, inlined)

	_, factories := newFake(t)

	// The fake, like CreateEgressPolicy, only checks the sec_ prefix.
	vars := config.Variables{"registry_token_secret_id": config.StringVariable("sec_example")}

	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{
				Config:          cfg,
				ConfigVariables: vars,
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckOutput("runs_on", "namespace-profile-build"),
					resource.TestCheckResourceAttr("namespace_runner_profile.build", "image_status", "ready"),
				),
			},
			{
				Config:          cfg,
				ConfigVariables: vars,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
			},
		},
	})
}
