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
      op            = "allow"
      match_domains = ["github.com", "*.github.com", "*.githubusercontent.com"]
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
