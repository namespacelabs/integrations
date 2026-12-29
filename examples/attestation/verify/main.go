//go:build go1.27

// Command verify checks an artifact and its Namespace attestation offline.
package main

import (
	"bytes"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"

	"namespacelabs.dev/integrations/auth/workloadidentity"
)

const signingContext = "example.artifact.sha256.v1"

func main() {
	keys := flag.String("keys", "", "trusted regional public key set (JSON)")
	tenant := flag.String("tenant", "", "expected tenant ID")
	instance := flag.String("instance", "", "expected instance ID")
	flag.Parse()
	if *keys == "" || *tenant == "" || *instance == "" || flag.NArg() != 2 {
		log.Fatal("usage: verify -keys keys.json -tenant ID -instance ID <file> <attestation.json>")
	}
	if err := verify(*keys, *tenant, *instance, flag.Arg(0), flag.Arg(1)); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("Verified %s for tenant %s, instance %s\n", flag.Arg(0), *tenant, *instance)
}

func verify(keysPath, tenant, instance, path, attestationPath string) error {
	raw, err := os.ReadFile(attestationPath)
	if err != nil {
		return err
	}
	var bundle struct{ Certificate, Envelope string }
	if err := json.Unmarshal(raw, &bundle); err != nil {
		return err
	}
	claims, err := workloadidentity.ParseKeyCertClaims(bundle.Certificate)
	if err != nil {
		return err
	}
	// Parsing only decodes the claims. Authenticate the original signed bytes
	// before using any identity or public key from the certificate.
	if err := verifyCertificate(keysPath, bundle.Certificate, claims.WorkloadRegion); err != nil {
		return err
	}
	if claims.TenantID != tenant || claims.InstanceID != instance || claims.KeyCustody != workloadidentity.KeyCustodyHostHeld || claims.IssuedAt <= 0 {
		return errors.New("certificate does not identify the expected host-held instance key")
	}
	env, err := workloadidentity.ParseSignedEnvelope(bundle.Envelope)
	if err != nil {
		return err
	}
	key := claims.Confirmation
	if key.Algorithm != workloadidentity.AlgorithmMLDSA44 || key.KeyID != workloadidentity.KeyID(key.PublicKey) {
		return errors.New("invalid certified key")
	}
	if env.Issuer != claims.Issuer || env.KeyID != key.KeyID || env.Context != signingContext {
		return errors.New("unexpected envelope issuer, key or signing context")
	}
	if env.InstanceID != claims.InstanceID {
		return errors.New("envelope instance_id does not match the verified certificate")
	}
	pub, err := mldsa.NewPublicKey(mldsa.MLDSA44(), key.PublicKey)
	if err != nil {
		return err
	}
	if err := mldsa.Verify(pub, env.Payload, env.Signature, &mldsa.Options{Context: signingContext}); err != nil {
		return fmt.Errorf("artifact signature: %w", err)
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if !bytes.Equal(h.Sum(nil), env.Payload) {
		return errors.New("artifact digest does not match signed digest")
	}
	return nil
}

func verifyCertificate(keysPath, encoded, region string) error {
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return err
	}
	var cert workloadidentity.KeyCertEnvelope
	if err := json.Unmarshal(raw, &cert); err != nil {
		return err
	}
	raw, err = os.ReadFile(keysPath)
	if err != nil {
		return err
	}
	var trust struct {
		Keys []struct{ Kid, Alg, Pub, Region string }
	}
	if err := json.Unmarshal(raw, &trust); err != nil {
		return err
	}
	for _, k := range trust.Keys {
		if k.Kid != cert.KeyID || k.Alg != workloadidentity.AlgorithmMLDSA65 || k.Region == "" || k.Region != region {
			continue
		}
		b, err := base64.RawURLEncoding.DecodeString(k.Pub)
		if err != nil || workloadidentity.KeyID(b) != k.Kid {
			return errors.New("invalid issuer public key or key ID")
		}
		pub, err := mldsa.NewPublicKey(mldsa.MLDSA65(), b)
		if err != nil {
			return err
		}
		if err := mldsa.Verify(pub, cert.Payload, cert.Signature, &mldsa.Options{Context: workloadidentity.KeyCertSignatureContext}); err != nil {
			return fmt.Errorf("certificate signature: %w", err)
		}
		return nil
	}
	return errors.New("no trusted issuer key for this certificate and region")
}
