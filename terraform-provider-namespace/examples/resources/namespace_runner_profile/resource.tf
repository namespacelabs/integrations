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
