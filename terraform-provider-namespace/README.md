# Terraform provider for Namespace

Manages [Namespace](https://namespace.so) workspace configuration as code:

- `namespace_runner_profile`: GitHub Actions runner profiles, including
  instance shapes, caches, network policies and custom runner images built from
  a Dockerfile or a list of apt packages.
- `namespace_egress_policy`: workspace egress policies that runner profiles
  (and other workloads) apply by tag.
- Data sources for both, to reference resources managed elsewhere, such as the
  built-in `default` runner profile.

See [`docs/`](docs) for the full reference and [`examples/complete`](examples/complete)
for a configuration that ties both resources together.

## Installation

The provider is not published to the Terraform Registry yet. To use it, build
it from this directory and point Terraform at the binary with a development
override (see [Development](#development)).

## Authentication

By default, the provider uses the first of these that is available:

1. `NSC_TOKEN_FILE`.
2. The workload token of a Namespace instance (`/var/run/nsc/token.json`).
3. The credentials stored by `nsc login`.

Set `token_file` in the provider block to use a specific token file.

## Known limitations

- Deleting a `namespace_egress_policy`, or changing its `tag` (which replaces
  it), does not check whether runner profiles still reference it. When a policy
  is deleted, profiles in the same configuration are updated or destroyed
  first, as long as they set `egress_policy_tag` from the policy's `tag`
  attribute rather than a literal string. When its `tag` changes, Terraform by
  default deletes the old policy before those profiles move to the new tag; set
  `lifecycle { create_before_destroy = true }` on the policy to avoid that gap.
  A profile managed elsewhere keeps the deleted tag and fails to update until it
  points at an existing policy.
- Runner profile updates replace the whole profile. Settings that only the
  dashboard exposes (such as label aliases and concurrency limits) are cleared
  when Terraform updates a profile.
- If a custom image build fails or times out while a runner profile is being created, the
  profile is marked as tainted, and the next apply deletes and recreates it
  with a new ID.

## Development

```sh
go test ./...        # Provider tests against the fakes in api/apitest (needs terraform in PATH).
go generate ./...    # Regenerate docs/ from the schema and examples/.
```

To try a local build with Terraform, install the provider with `go install .`
(it lands in `$(go env GOPATH)/bin`, or `$GOBIN` if set) and add a
[development override](https://developer.hashicorp.com/terraform/cli/config/config-file#development-overrides-for-provider-developers)
for that directory to `~/.terraformrc`:

```hcl
provider_installation {
  dev_overrides {
    "namespacelabs/namespace" = "/Users/you/go/bin"
  }
  direct {}
}
```

With a development override, skip `terraform init` and run `terraform plan`
or `terraform apply` directly.
