terraform {
  required_providers {
    namespace = {
      source = "namespacelabs/namespace"
    }
  }
}

# Uses NSC_TOKEN_FILE, the instance workload token, or `nsc login` credentials.
provider "namespace" {}
