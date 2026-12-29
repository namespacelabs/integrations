# Sign an artifact inside a Namespace instance

From the integrations repository root, run this in a guest with access to the
Namespace control socket (`NAMESPACE_CONTROL_SOCK`, default `/var/run/nsc/control.sock`):

```sh
go run ./examples/attestation README.md > attestation.json
```

Replace `README.md` with your build artifact. Keep `attestation.json` alongside it.
The JSON contains the instance key certificate and a signed envelope whose payload
is the raw 32-byte SHA-256 digest. The private key stays on the host.

## Inspect an attestation

```sh
go run ./examples/attestation/verify/describe attestation.json
```

`describe` shows the certificate and envelope separately so you can compare
their issuers and key IDs. It also prints the claimed instance, signing context
and artifact digest. **The output is unverified.** You need only the JSON file
to inspect it. Use the verifier below before trusting any claims.

## Verify offline

Build the verifier with Go 1.27 or later for `crypto/mldsa`. Copy the binary,
artifact and attestation to the offline machine. The binary needs no guest
socket, credentials or network connection.

```sh
go build -o verify-attestation ./examples/attestation/verify
```

Provision `keys.json` separately from a trusted source of Namespace regional
issuer public keys. Set `TENANT_ID` and `INSTANCE_ID` from the build record you
trust. Never take these expected values or the trust keys from the attestation.

```sh
./verify-attestation -keys keys.json -tenant "$TENANT_ID" -instance "$INSTANCE_ID" README.md attestation.json
```

The key set has this shape. `pub` is the raw ML-DSA-65 public key and `kid` is
its SHA-256 digest, both encoded as unpadded base64url. `region` restricts the
key to the certified workload region.

```json
{"keys":[{"kid":"<key ID>","alg":"ML-DSA-65","pub":"<public key>","region":"<workload region>"}]}
```

The verifier exits nonzero if any of these checks fail:

1. Verify the certificate against a separately trusted Namespace regional issuer
   key. Check the expected tenant, instance and host-held key custody.
2. Match the envelope's issuer and key ID to the certificate. Verify the signature
   over the payload with the certified public key and context `example.artifact.sha256.v1`.
3. Hash the artifact and compare the digest bytes with the verified payload.

The SDK's `ParseKeyCertClaims` and `ParseSignedEnvelope` only decode data.
This example signs a digest. It doesn't prove which process built the artifact
or whether the build used a particular source revision.
