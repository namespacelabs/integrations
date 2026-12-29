// Command describe inspects an attestation without verifying either signature.
package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"time"

	"namespacelabs.dev/integrations/auth/workloadidentity"
)

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: describe <attestation.json>")
	}
	raw, err := os.ReadFile(os.Args[1])
	if err != nil {
		log.Fatal(err)
	}
	var bundle struct{ Certificate, Envelope string }
	if err := json.Unmarshal(raw, &bundle); err != nil {
		log.Fatal(err)
	}
	claims, err := workloadidentity.ParseKeyCertClaims(bundle.Certificate)
	if err != nil {
		log.Fatal(err)
	}
	env, err := workloadidentity.ParseSignedEnvelope(bundle.Envelope)
	if err != nil {
		log.Fatal(err)
	}

	fmt.Println("UNVERIFIED: neither signature nor the artifact has been checked.")
	fmt.Printf("\nCertificate\n  Issuer: %q\n  Issued: %s\n", claims.Issuer, time.Unix(claims.IssuedAt, 0).UTC().Format(time.RFC3339))
	fmt.Printf("  Tenant: %q\n  Instance: %q\n  Run generation: %d\n", claims.TenantID, claims.InstanceID, claims.RunGeneration)
	fmt.Printf("  Region: %q\n  Site: %q\n  Continent: %q\n", claims.WorkloadRegion, claims.WorkloadSite, claims.WorkloadContinent)
	fmt.Printf("  Key ID: %q\n  Algorithm: %q\n  Custody: %q\n", claims.Confirmation.KeyID, claims.Confirmation.Algorithm, claims.KeyCustody)
	fmt.Printf("\nEnvelope\n  Issuer: %q\n  Key ID: %q\n  Algorithm: %q\n  Context: %q\n", env.Issuer, env.KeyID, env.Algorithm, env.Context)
	fmt.Printf("  Instance: %q\n", env.InstanceID)
	if env.Context == "example.artifact.sha256.v1" && len(env.Payload) == sha256.Size {
		fmt.Printf("  SHA-256: %x\n", env.Payload)
	} else {
		fmt.Printf("  Payload: %d bytes\n", len(env.Payload))
	}
}
