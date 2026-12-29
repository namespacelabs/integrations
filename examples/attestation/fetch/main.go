// Command fetch restores the certificate for a saved signed envelope.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"namespacelabs.dev/integrations/api/compute"
	"namespacelabs.dev/integrations/auth"
	"namespacelabs.dev/integrations/auth/workloadidentity"
	computepb "namespacelabs.dev/integrations/proto/namespace/cloud/compute/v1beta"
)

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: fetch <envelope.txt>")
	}
	if err := fetch(os.Args[1]); err != nil {
		log.Fatal(err)
	}
}

func fetch(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	envelope := strings.TrimSpace(string(raw))
	env, err := workloadidentity.ParseSignedEnvelope(envelope)
	if err != nil {
		return err
	}

	token, err := auth.LoadDefaults()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	client, err := compute.NewClient(ctx, token)
	if err != nil {
		return err
	}
	defer client.Close()

	resp, err := client.Compute.GetInstanceKeyCertificate(ctx, &computepb.GetInstanceKeyCertificateRequest{
		InstanceId: env.InstanceID,
		KeyId:      env.KeyID,
	})
	if err != nil {
		return fmt.Errorf("fetch instance key certificate: %w", err)
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]string{
		"certificate": resp.Certificate,
		"envelope":    envelope,
	})
}
