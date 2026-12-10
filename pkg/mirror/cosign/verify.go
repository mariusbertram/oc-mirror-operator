// Package cosign provides optional cosign/sigstore public-key signature
// verification for container images. Unlike OpenShift release payloads
// (pkg/release), which are always verified against embedded Red Hat keys,
// there is no single trusted signer for third-party operator catalogs — so
// verification here is opt-in per catalog, with the public key supplied by
// the caller (typically loaded from a Kubernetes Secret referenced in the
// ImageSet spec).
//
// Both cosign v3 Sigstore bundles attached via OCI 1.1 referrers (including
// the sha256-<hex> fallback index tag) and legacy cosign v2 tag-based
// signatures (sha256-<hex>.sig) are recognised.
package cosign

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/regclient/regclient/types/descriptor"
	"github.com/regclient/regclient/types/errs"
	"github.com/regclient/regclient/types/ref"
	"github.com/sigstore/sigstore/pkg/cryptoutils"
	"github.com/sigstore/sigstore/pkg/signature"

	mirrorclient "github.com/mariusbertram/oc-mirror-operator/pkg/mirror/client"
)

// signatureAnnotationKey is the OCI layer annotation cosign attaches the
// base64-encoded signature under. This has been stable since cosign's
// initial release and is unrelated to the (optional) keyless/Rekor bundle
// annotations, so plain public-key verification only needs this one.
const signatureAnnotationKey = "dev.cosignproject.cosign/signature"

// certificateAnnotationKey is the annotation cosign attaches the PEM-encoded
// signing certificate under, for signatures produced via the keyless
// (Fulcio/Rekor) flow. Absent for plain public-key-pair signatures.
const certificateAnnotationKey = "dev.sigstore.cosign/certificate"

// simpleSigningPayload is the "simple signing" payload format cosign signs
// for container image signatures, matching
// https://github.com/containers/image/blob/main/docs/atomic-signature.md —
// only the field needed to cross-check the signed digest is declared.
type simpleSigningPayload struct {
	Critical struct {
		Image struct {
			DockerManifestDigest string `json:"docker-manifest-digest"`
		} `json:"image"`
	} `json:"critical"`
}

// VerifyImageSignature fetches the cosign signature attached to the image at
// imageRef (whose manifest digest is imageDigest, a "sha256:<hex>" string)
// and verifies it against publicKeyPEM (a PEM-encoded public key, as
// produced by "cosign generate-key-pair"). It checks cosign v3 Sigstore
// bundles attached as OCI 1.1 referrers (including the sha256-<hex> fallback
// index tag) first, and falls back to the legacy sha256-<hex>.sig tag.
// Returns nil if at least one attached signature is valid and attests to
// imageDigest; otherwise returns an error describing why no signature could
// be verified.
func VerifyImageSignature(ctx context.Context, client *mirrorclient.MirrorClient, imageRef, imageDigest string, publicKeyPEM []byte) error {
	pubKey, err := cryptoutils.UnmarshalPEMToPublicKey(publicKeyPEM)
	if err != nil {
		return fmt.Errorf("parse cosign public key: %w", err)
	}
	bundleVerifier, err := loadBundleVerifier(pubKey)
	if err != nil {
		return fmt.Errorf("load verifier for public key: %w", err)
	}
	legacyVerifier, err := loadLegacyVerifier(pubKey)
	if err != nil {
		return fmt.Errorf("load verifier for public key: %w", err)
	}

	return verifySignature(ctx, client, imageRef, imageDigest, bundleVerifier, legacyVerifier)
}

// HasValidSignature checks that a well-formed cosign signature exists for
// the image at imageRef (digest imageDigest, "sha256:<hex>"), without
// verifying it against any particular trusted public key or identity — for
// that, use VerifyImageSignature with a known key. It checks cosign v3
// Sigstore bundles attached as OCI 1.1 referrers (including the sha256-<hex>
// fallback index tag) first, and falls back to the legacy sha256-<hex>.sig
// tag.
//
// A signature counts as valid here when its signature bytes decode and its
// payload/digest attests to imageDigest (non-signature attestations such as
// SPDX SBOM or OpenVEX bundles do not count); when the signature also carries
// an embedded certificate (keyless/Fulcio flow), the signature is additionally
// checked against that certificate's public key, which proves internal
// consistency (the signature was produced by whoever holds the matching
// private key) but not that the certificate itself is trusted.
//
// This is a presence/shape check intended to catch images with no signature
// at all (or a corrupted/mismatched one) — it does not protect against an
// attacker publishing their own image signed with their own key or
// self-issued certificate. Returns nil if at least one valid signature is
// found; otherwise an error describing why none could be confirmed.
func HasValidSignature(ctx context.Context, client *mirrorclient.MirrorClient, imageRef, imageDigest string) error {
	return verifySignature(ctx, client, imageRef, imageDigest, nil, nil)
}

func verifySignature(ctx context.Context, client *mirrorclient.MirrorClient, imageRef, imageDigest string, bundleVerifier, legacyVerifier signature.Verifier) error {
	subjRef, sigRef, err := parseImageRefs(imageRef, imageDigest)
	if err != nil {
		return fmt.Errorf("build signature reference: %w", err)
	}

	attempted, refErr := verifyReferrerBundles(ctx, client, subjRef, imageDigest, bundleVerifier)
	if attempted > 0 && refErr == nil {
		return nil
	}

	legacyErr := verifyLegacySignature(ctx, client, sigRef, imageDigest, legacyVerifier)
	if legacyErr == nil {
		return nil
	}
	if attempted > 0 && refErr != nil {
		if errors.Is(legacyErr, errs.ErrNotFound) {
			return fmt.Errorf("no valid signature found in referrers for %s: %w", subjRef.CommonName(), refErr)
		}
		return fmt.Errorf("no valid signature found in referrers (%w) or at %s (%w)", refErr, sigRef.CommonName(), legacyErr)
	}
	return legacyErr
}

func verifyLegacySignature(ctx context.Context, client *mirrorclient.MirrorClient, sigRef ref.Ref, imageDigest string, verifier signature.Verifier) error {
	m, err := client.ManifestGet(ctx, sigRef)
	if err != nil {
		return fmt.Errorf("fetch signature manifest %s: %w", sigRef.CommonName(), err)
	}
	layers, err := m.GetLayers() //nolint:staticcheck
	if err != nil {
		return fmt.Errorf("get signature layers: %w", err)
	}
	if len(layers) == 0 {
		return fmt.Errorf("no signatures found at %s", sigRef.CommonName())
	}

	var lastErr error
	for _, layer := range layers {
		if err := verifyLegacyLayer(ctx, client, sigRef, layer, imageDigest, verifier); err != nil {
			lastErr = err
			continue
		}
		return nil
	}
	return fmt.Errorf("no valid signature found at %s: %w", sigRef.CommonName(), lastErr)
}

// verifyLegacyLayer checks a single legacy .sig manifest layer: its annotation
// must carry a base64 signature, its blob must be a simple signing payload
// attesting to imageDigest, and when verifier is non-nil (or an embedded
// certificate annotation is present in presence mode) the signature must
// verify cryptographically.
func verifyLegacyLayer(ctx context.Context, client *mirrorclient.MirrorClient, sigRef ref.Ref, layer descriptor.Descriptor, imageDigest string, verifier signature.Verifier) error {
	sigB64, ok := layer.Annotations[signatureAnnotationKey]
	if !ok || sigB64 == "" {
		return fmt.Errorf("signature layer missing %s annotation", signatureAnnotationKey)
	}
	sigBytes, err := base64.StdEncoding.DecodeString(sigB64)
	if err != nil {
		return fmt.Errorf("decode signature: %w", err)
	}

	rdr, err := client.BlobGet(ctx, sigRef, layer)
	if err != nil {
		return fmt.Errorf("fetch signature payload: %w", err)
	}
	payload, err := readCapped(rdr, maxSignaturePayloadBytes)
	_ = rdr.Close()
	if err != nil {
		return fmt.Errorf("read signature payload: %w", err)
	}

	var sp simpleSigningPayload
	if err := json.Unmarshal(payload, &sp); err != nil {
		return fmt.Errorf("parse signature payload: %w", err)
	}
	if sp.Critical.Image.DockerManifestDigest != imageDigest {
		return fmt.Errorf("signature payload digest %q does not match expected %q",
			sp.Critical.Image.DockerManifestDigest, imageDigest)
	}

	if verifier != nil {
		if err := verifier.VerifySignature(bytes.NewReader(sigBytes), bytes.NewReader(payload)); err != nil {
			return fmt.Errorf("signature verification failed: %w", err)
		}
		return nil
	}

	certPEM, hasCert := layer.Annotations[certificateAnnotationKey]
	if !hasCert || certPEM == "" {
		// Plain public-key-pair signature with no embedded key material to
		// self-check against — existence + digest binding is all that can be
		// confirmed without a configured trusted key.
		return nil
	}
	cert, err := cryptoutils.UnmarshalCertificatesFromPEM([]byte(certPEM))
	if err != nil || len(cert) == 0 {
		return fmt.Errorf("parse embedded certificate: %w", err)
	}
	embeddedVerifier, err := loadLegacyVerifier(cert[0].PublicKey)
	if err != nil {
		return fmt.Errorf("load verifier for embedded certificate key: %w", err)
	}
	if err := embeddedVerifier.VerifySignature(bytes.NewReader(sigBytes), bytes.NewReader(payload)); err != nil {
		return fmt.Errorf("signature does not match embedded certificate: %w", err)
	}
	return nil
}

// loadBundleVerifier loads a verifier using the key's default hash algorithm
// (e.g. SHA-256 for P-256/RSA, SHA-384 for P-384, SHA-512 for P-521, pure
// Ed25519 for Ed25519), matching cosign v3 Sigstore bundle signing.
func loadBundleVerifier(pubKey crypto.PublicKey) (signature.Verifier, error) {
	if v, err := signature.LoadDefaultVerifier(pubKey); err == nil {
		return v, nil
	}
	return signature.LoadVerifier(pubKey, crypto.SHA256)
}

// loadLegacyVerifier loads a verifier for legacy cosign v2 .sig layers, which
// sign with SHA-256 for ECDSA (including P-384/P-521) and RSA keys, and pure
// Ed25519 for Ed25519 keys.
func loadLegacyVerifier(pubKey crypto.PublicKey) (signature.Verifier, error) {
	if _, ok := pubKey.(ed25519.PublicKey); ok {
		return signature.LoadDefaultVerifier(pubKey)
	}
	return signature.LoadVerifier(pubKey, crypto.SHA256)
}

// parseImageRefs parses imageRef and validates imageDigest, returning both the
// digest-addressed subject reference (used for OCI 1.1 referrers) and the
// legacy cosign signature tag reference (sha256-<hex>.sig).
func parseImageRefs(imageRef, imageDigest string) (ref.Ref, ref.Ref, error) {
	r, err := ref.New(imageRef)
	if err != nil {
		return ref.Ref{}, ref.Ref{}, fmt.Errorf("parse image reference %s: %w", imageRef, err)
	}
	hexStr := strings.TrimPrefix(imageDigest, "sha256:")
	if hexStr == "" || hexStr == imageDigest {
		return ref.Ref{}, ref.Ref{}, fmt.Errorf("image digest %q is not a sha256 digest", imageDigest)
	}
	subjRef := r.SetDigest(imageDigest)
	sigRef := r.SetTag("sha256-" + hexStr + ".sig")
	return subjRef, sigRef, nil
}
