// Command attestation signs a file's SHA-256 digest inside a Namespace instance.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"time"

	"namespacelabs.dev/integrations/auth/workloadidentity"
)

const signingContext = "example.artifact.sha256.v1"

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: attestation <file>")
	}
	if err := attest(os.Args[1]); err != nil {
		log.Fatal(err)
	}
}

func attest(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	// Sign a fixed-size digest so the artifact can exceed the 64 KiB signing limit.
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}

	socket := os.Getenv("NAMESPACE_CONTROL_SOCK")
	if socket == "" {
		socket = "/var/run/nsc/control.sock"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	client, err := workloadidentity.DialEndpoint(ctx, "unix://"+socket)
	if err != nil {
		return err
	}
	defer client.Close()

	// Pin the signing request to the key whose certificate we include.
	cert, err := client.GetKeyCertificate(ctx, "")
	if err != nil {
		return fmt.Errorf("get instance key certificate: %w", err)
	}
	envelope, err := client.SignValue(ctx, cert.Key.KeyID, h.Sum(nil), signingContext)
	if err != nil {
		return fmt.Errorf("sign artifact digest: %w", err)
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]string{
		"certificate": cert.Certificate,
		"envelope":    envelope,
	})
}
