terraform {
  required_providers {
    namespace = {
      source = "namespacelabs/namespace"
    }
  }
}

# Uses NSC_TOKEN_FILE, the instance workload token, or `nsc login` credentials.
provider "namespace" {}

# ID of a Vault secret holding the registry credential, for example the one
# printed by `nsc vault add`. Every secret an egress policy references must
# exist: instances using the policy fail to start otherwise.
variable "registry_token_secret_id" {
  type = string
}

resource "namespace_egress_policy" "ci" {
  tag                    = "ci"
  description            = "Egress for CI runners"
  mode                   = "block"
  deep_packet_inspection = true

  rules = [
    {
      # GitHub, plus the Namespace container registry for pulling the custom
      # runner image.
      op            = "allow"
      match_domains = ["github.com", "*.github.com", "*.githubusercontent.com", "nscr.io", "*.nscr.io"]
    },
    {
      # Adds a credential to requests to the internal registry.
      op            = "inject"
      match_domains = ["registry.example.com"]
      inject = {
        header_name    = "Authorization"
        from_secret_id = var.registry_token_secret_id
      }
    },
  ]
}

resource "namespace_runner_profile" "build" {
  tag         = "build"
  description = "Linux builders with a custom image"
  os          = "ubuntu-24.04"

  instance_shape = {
    virtual_cpu      = 8
    memory_megabytes = 16384
    machine_arch     = "amd64"
  }

  builder_mode = "local_cache"
  cache_volumes = [{
    size_gb         = 100
    container_cache = true
    git_mirror      = true
  }]

  # Built on top of the Namespace base image. Apply waits for the build.
  custom_image = {
    dockerfile = file("${path.module}/runner.Dockerfile")
  }

  network_policy = {
    egress            = "tag"
    egress_policy_tag = namespace_egress_policy.ci.tag
  }

  # Change to rebuild the image, for example to pick up a newer base image.
  rebuild_triggers = {
    base = "2026-12"
  }
}

output "runs_on" {
  value = "namespace-profile-${namespace_runner_profile.build.tag}"
}
