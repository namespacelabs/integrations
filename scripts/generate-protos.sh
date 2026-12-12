#!/usr/bin/env bash

set -euo pipefail

cd "$(dirname "$0")/.."

INTERNAL="${NS_INTERNAL:-../internal}"
if [[ ! -d "$INTERNAL/public/proto" ]]; then
	echo "error: internal checkout not found at $INTERNAL (set NS_INTERNAL)" >&2
	exit 1
fi

buf generate "$INTERNAL/public" \
	--exclude-path "$INTERNAL/public/proto/namespace/cloud/integrations/bazel/v1beta"

exec buf generate "$INTERNAL/vm/guest/proto" \
	--path "$INTERNAL/vm/guest/proto/identity.proto" \
	--template '{"version":"v2","managed":{"enabled":true,"override":[{"file_option":"go_package","value":"namespacelabs.dev/integrations/proto/namespace/workload;workload"}]},"plugins":[{"remote":"buf.build/protocolbuffers/go:v1.36.11","out":"proto/namespace/workload","opt":"paths=source_relative"},{"remote":"buf.build/grpc/go:v1.6.1","out":"proto/namespace/workload","opt":"paths=source_relative"}]}'
