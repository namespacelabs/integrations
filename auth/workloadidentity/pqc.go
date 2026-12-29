package workloadidentity

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const (
	GrantPrefix = "nscy_"

	AuthScheme = "DPoP"
	PoPHeader  = "dpop"

	AlgorithmMLDSA44 = "ML-DSA-44"
	AlgorithmMLDSA65 = "ML-DSA-65"

	MLDSA44PublicKeySize = 1312
	MLDSA44SignatureSize = 2420

	GrantSignatureContext   = "namespace.workload.grant.v1"
	KeyCertSignatureContext = "namespace.workload.keycert.v1"
	PoPSignatureContext     = "namespace.workload.pop.v1"

	EnvelopeVersion = 1

	MaxSignMessageBytes   = 64 * 1024
	MaxSignContextBytes   = 255
	MaxAudienceBytes      = 1024
	MaxTokenSize          = 32 * 1024
	MaxKeyCertSize        = 16 * 1024
	MaxSignedEnvelopeSize = 128 * 1024
)

type KeyCustody string

const (
	KeyCustodyUnspecified   KeyCustody = ""
	KeyCustodyHostHeld      KeyCustody = "host_held"
	KeyCustodyGuestSoftware KeyCustody = "guest_software"
)

type HolderKey struct {
	Algorithm string `json:"alg"`
	KeyID     string `json:"kid"`
	PublicKey []byte `json:"pub"`
}

type GrantEnvelope struct {
	Version   int    `json:"v"`
	Algorithm string `json:"alg"`
	KeyID     string `json:"kid"`
	Payload   []byte `json:"payload"`
	Signature []byte `json:"sig"`
}

type GrantClaims struct {
	TokenID           string            `json:"token_id"`
	Issuer            string            `json:"iss"`
	Audience          string            `json:"aud"`
	Subject           string            `json:"sub,omitempty"`
	IssuedAt          int64             `json:"iat"`
	NotBefore         int64             `json:"nbf"`
	ExpiresAt         int64             `json:"exp"`
	TenantID          string            `json:"tenant_id"`
	TenantVisibleName string            `json:"tenant_visible_name,omitempty"`
	OwnerID           string            `json:"owner_id,omitempty"`
	EmployeeOwned     bool              `json:"employee_owned,omitempty"`
	InstanceID        string            `json:"instance_id"`
	RunGeneration     uint64            `json:"run_generation,omitempty"`
	WorkloadRegion    string            `json:"workload_region,omitempty"`
	WorkloadSite      string            `json:"workload_site,omitempty"`
	WorkloadContinent string            `json:"workload_continent,omitempty"`
	WorkloadLabels    map[string]string `json:"workload_labels,omitempty"`
	Permissions       string            `json:"permissions,omitempty"`
	KeyCustody        KeyCustody        `json:"key_custody"`
	Confirmation      HolderKey         `json:"cnf"`
}

type KeyCertEnvelope struct {
	Version   int    `json:"v"`
	Algorithm string `json:"alg"`
	KeyID     string `json:"kid"`
	Payload   []byte `json:"payload"`
	Signature []byte `json:"sig"`
}

type KeyCertClaims struct {
	Issuer            string     `json:"iss"`
	IssuedAt          int64      `json:"iat"`
	TenantID          string     `json:"tenant_id"`
	InstanceID        string     `json:"instance_id"`
	RunGeneration     uint64     `json:"run_generation,omitempty"`
	WorkloadRegion    string     `json:"workload_region,omitempty"`
	WorkloadSite      string     `json:"workload_site,omitempty"`
	WorkloadContinent string     `json:"workload_continent,omitempty"`
	KeyCustody        KeyCustody `json:"key_custody"`
	Confirmation      HolderKey  `json:"cnf"`
}

type SignedEnvelope struct {
	Version    int    `json:"v"`
	Algorithm  string `json:"alg"`
	Issuer     string `json:"iss"`
	KeyID      string `json:"kid"`
	InstanceID string `json:"instance_id"` // Routing hint; compare with the verified certificate.
	Context    string `json:"ctx,omitempty"`
	Payload    []byte `json:"payload,omitempty"`
	Signature  []byte `json:"sig"`
}

type PoPEnvelope struct {
	Version   int    `json:"v"`
	Algorithm string `json:"alg"`
	KeyID     string `json:"kid"`
	Payload   []byte `json:"payload"`
	Signature []byte `json:"sig"`
}

type PoPClaims struct {
	JTI        string `json:"jti"`
	IssuedAt   int64  `json:"iat"`
	Method     string `json:"htm"`
	Target     string `json:"htu"`
	TokenHash  string `json:"ath"`
	BodySHA256 string `json:"body_sha256,omitempty"`
}

func KeyID(publicKey []byte) string {
	sum := sha256.Sum256(publicKey)
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func TokenHash(grant string) string {
	sum := sha256.Sum256([]byte(grant))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func ParseSignedEnvelope(rawEnvelope string) (SignedEnvelope, error) {
	if len(rawEnvelope) == 0 || len(rawEnvelope) > MaxSignedEnvelopeSize {
		return SignedEnvelope{}, errors.New("invalid signed envelope size")
	}
	rawEnv, err := base64.RawURLEncoding.DecodeString(rawEnvelope)
	if err != nil {
		return SignedEnvelope{}, fmt.Errorf("decode signed envelope: %w", err)
	}
	var env SignedEnvelope
	if err := json.Unmarshal(rawEnv, &env); err != nil {
		return SignedEnvelope{}, fmt.Errorf("parse signed envelope: %w", err)
	}
	if env.Version != EnvelopeVersion || env.Algorithm != AlgorithmMLDSA44 {
		return SignedEnvelope{}, errors.New("unsupported signed envelope version or algorithm")
	}
	if env.Issuer == "" || env.InstanceID == "" || env.KeyID == "" || len(env.Signature) == 0 {
		return SignedEnvelope{}, errors.New("incomplete signed envelope")
	}
	return env, nil
}

// ParseGrantClaims decodes an unverified nscy_ workload grant's claims.
func ParseGrantClaims(grant string) (GrantClaims, error) {
	if len(grant) == 0 || len(grant) > MaxTokenSize {
		return GrantClaims{}, errors.New("invalid workload grant size")
	}
	encoded, ok := strings.CutPrefix(grant, GrantPrefix)
	if !ok || encoded == "" {
		return GrantClaims{}, errors.New("workload grant missing nscy_ prefix")
	}
	rawEnv, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return GrantClaims{}, fmt.Errorf("decode workload grant envelope: %w", err)
	}
	var env GrantEnvelope
	if err := json.Unmarshal(rawEnv, &env); err != nil {
		return GrantClaims{}, fmt.Errorf("parse workload grant envelope: %w", err)
	}
	if env.Version != EnvelopeVersion || env.Algorithm != AlgorithmMLDSA65 || len(env.Payload) == 0 {
		return GrantClaims{}, errors.New("unsupported workload grant envelope")
	}
	var claims GrantClaims
	if err := json.Unmarshal(env.Payload, &claims); err != nil {
		return GrantClaims{}, fmt.Errorf("parse workload grant claims: %w", err)
	}
	return claims, nil
}

// ParseKeyCertClaims decodes an unverified instance key certificate's claims.
func ParseKeyCertClaims(rawCert string) (KeyCertClaims, error) {
	if len(rawCert) == 0 || len(rawCert) > MaxKeyCertSize {
		return KeyCertClaims{}, errors.New("invalid key certificate size")
	}
	rawEnv, err := base64.RawURLEncoding.DecodeString(rawCert)
	if err != nil {
		return KeyCertClaims{}, fmt.Errorf("decode key certificate envelope: %w", err)
	}
	var env KeyCertEnvelope
	if err := json.Unmarshal(rawEnv, &env); err != nil {
		return KeyCertClaims{}, fmt.Errorf("parse key certificate envelope: %w", err)
	}
	if env.Version != EnvelopeVersion || env.Algorithm != AlgorithmMLDSA65 || len(env.Payload) == 0 {
		return KeyCertClaims{}, errors.New("unsupported key certificate envelope")
	}
	var claims KeyCertClaims
	if err := json.Unmarshal(env.Payload, &claims); err != nil {
		return KeyCertClaims{}, fmt.Errorf("parse key certificate claims: %w", err)
	}
	return claims, nil
}

func isReservedProtocolContext(sigContext string) bool {
	return sigContext == GrantSignatureContext || sigContext == KeyCertSignatureContext || sigContext == PoPSignatureContext
}

func isReservedIssuerContext(sigContext string) bool {
	return sigContext == GrantSignatureContext || sigContext == KeyCertSignatureContext
}

func randomBase64URL(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
