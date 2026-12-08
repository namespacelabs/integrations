ARG NAMESPACE_BASE_IMAGE_REF
FROM ${NAMESPACE_BASE_IMAGE_REF}

# The base image runs as a non-root user with passwordless sudo.
RUN sudo apt-get update && sudo apt-get install -y --no-install-recommends jq protobuf-compiler \
  && sudo rm -rf /var/lib/apt/lists/*
