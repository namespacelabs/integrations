// Command terraform-provider-namespace is the Terraform provider for Namespace.
package main

import (
	"context"
	"flag"
	"log"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"namespacelabs.dev/integrations/terraform-provider-namespace/internal/provider"
)

//go:generate go tool tfplugindocs generate --provider-name namespace

// Set by goreleaser.
var version = "dev"

func main() {
	var debug bool
	flag.BoolVar(&debug, "debug", false, "run the provider with support for debuggers like delve")
	flag.Parse()

	err := providerserver.Serve(context.Background(), provider.New(version), providerserver.ServeOpts{
		Address: "registry.terraform.io/namespacelabs/namespace",
		Debug:   debug,
	})
	if err != nil {
		log.Fatal(err)
	}
}
