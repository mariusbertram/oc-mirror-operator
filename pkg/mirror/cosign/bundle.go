package cosign

import (
	"bytes"
	"context"
	"crypto"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/regclient/regclient/types/descriptor"
	"github.com/regclient/regclient/types/manifest"
	"github.com/regclient/regclient/types/ref"
	bundlepb "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	commonpb "github.com/sigstore/protobuf-specs/gen/pb-go/common/v1"
	dssepb "github.com/sigstore/protobuf-specs/gen/pb-go/dsse"
	"github.com/sigstore/sigstore/pkg/signature"
	"github.com/sigstore/sigstore/pkg/signature/options"
	"google.golang.org/protobuf/encoding/protojson"

	mirrorclient "github.com/mariusbertram/oc-mirror-operator/pkg/mirror/client"
)

const (
	// sigstoreBundleMediaTypePrefix matches Sigstore bundle OCI artifact and
	// layer media types (e.g. "application/vnd.dev.sigstore.bundle.v0.3+json"
	// and "application/vnd.dev.sigstore.bundle+json;version=0.1..0.3").
	sigstoreBundleMediaTypePrefix = "application/vnd.dev.sigstore.bundle"

	// bundlePredicateTypeAnnotation is the optional OCI manifest/descriptor
	// annotation cosign v3 sets to mirror the inner in-toto predicateType. It
	// is used only as a skip hint for non-signature attestations (such as
	// large SBOMs); acceptance always verifies the signed bundle payload.
	bundlePredicateTypeAnnotation = "dev.sigstore.bundle.predicateType"

	inTotoPayloadType        = "application/vnd.in-toto+json"
	simpleSigningPayloadType = "application/vnd.dev.cosign.simplesigning.v1+json"
	cosignSignPredicateType  = "https://sigstore.dev/cosign/sign/v1"
	inTotoStatementTypeV1    = "https://in-toto.io/Statement/v1"
	inTotoStatementTypeV01   = "https://in-toto.io/Statement/v0.1"

	// maxSignaturePayloadBytes caps downloaded signature/bundle blobs so a
	// huge or malicious registry object cannot exhaust memory.
	maxSignaturePayloadBytes int64 = 4 << 20 // 4 MiB
)

// errNotImageSignature marks a Sigstore bundle that is a non-signature
// attestation (e.g. SPDX SBOM or OpenVEX) rather than a container image
// signature, so it is skipped without overwriting a real signature failure.
var errNotImageSignature = errors.New("bundle is not an image signature")

type inTotoStatement struct {
	Type          string          `json:"_type"`
	Subject       []inTotoSubject `json:"subject"`
	PredicateType string          `json:"predicateType"`
}

type inTotoSubject struct {
	Name   string            `json:"name"`
	Digest map[string]string `json:"digest"`
}

func isSigstoreBundleMediaType(mediaType string) bool {
	return strings.HasPrefix(mediaType, sigstoreBundleMediaTypePrefix)
}

func isSkippedPredicateAnnotation(annotations map[string]string) bool {
	if len(annotations) == 0 {
		return false
	}
	pt := annotations[bundlePredicateTypeAnnotation]
	return pt != "" && pt != cosignSignPredicateType
}

// verifyReferrerBundles inspects OCI 1.1 referrers (including the sha256-<hex>
// fallback index tag, handled by regclient.ReferrerList) of subjRef for a
// cosign v3 Sigstore bundle image signature bound to imageDigest.
//
// It returns (attempted, nil) with attempted > 0 as soon as a valid image
// signature bundle is verified. If no image signature bundle was found (e.g.
// empty referrers, only attestations, or ReferrerList failed), attempted is 0.
// If at least one candidate image signature bundle was inspected and all
// failed, attempted > 0 and err holds the last verification failure.
func verifyReferrerBundles(
	ctx context.Context,
	client *mirrorclient.MirrorClient,
	subjRef ref.Ref,
	imageDigest string,
	verifier signature.Verifier,
) (int, error) {
	rl, err := client.ReferrerList(ctx, subjRef)
	if err != nil {
		return 0, fmt.Errorf("list referrers for %s: %w", subjRef.CommonName(), err)
	}

	var attempted int
	var lastErr error
	for _, desc := range rl.Descriptors {
		if !isSigstoreBundleMediaType(desc.ArtifactType) {
			continue
		}
		if isSkippedPredicateAnnotation(desc.Annotations) {
			continue
		}
		if desc.Digest == "" {
			continue
		}

		n, err := verifyReferrerDescriptor(ctx, client, subjRef, desc, imageDigest, verifier)
		if err == nil && n > 0 {
			return attempted + n, nil
		}
		if n > 0 && err != nil {
			attempted += n
			lastErr = err
		}
	}
	return attempted, lastErr
}

// verifyReferrerDescriptor fetches one Sigstore bundle referrer manifest and
// checks its bundle layers.
func verifyReferrerDescriptor(
	ctx context.Context,
	client *mirrorclient.MirrorClient,
	subjRef ref.Ref,
	desc descriptor.Descriptor,
	imageDigest string,
	verifier signature.Verifier,
) (int, error) {
	refManifestRef := subjRef.SetDigest(desc.Digest.String())
	m, err := client.ManifestGet(ctx, refManifestRef)
	if err != nil {
		return 1, fmt.Errorf("fetch referrer manifest %s: %w", desc.Digest.String(), err)
	}
	if annotator, ok := m.(manifest.Annotator); ok {
		if annotations, annErr := annotator.GetAnnotations(); annErr == nil && isSkippedPredicateAnnotation(annotations) {
			return 0, nil
		}
	}
	layers, err := m.GetLayers() //nolint:staticcheck
	if err != nil {
		return 1, fmt.Errorf("get referrer manifest layers: %w", err)
	}

	var attempted int
	var lastErr error
	for _, layer := range layers {
		if !isSigstoreBundleMediaType(layer.MediaType) {
			continue
		}
		err := verifyBundleLayer(ctx, client, refManifestRef, layer, imageDigest, verifier)
		if err == nil {
			return attempted + 1, nil
		}
		if errors.Is(err, errNotImageSignature) {
			continue
		}
		attempted++
		lastErr = err
	}
	return attempted, lastErr
}

func verifyBundleLayer(
	ctx context.Context,
	client *mirrorclient.MirrorClient,
	manifestRef ref.Ref,
	layer descriptor.Descriptor,
	imageDigest string,
	verifier signature.Verifier,
) error {
	rdr, err := client.BlobGet(ctx, manifestRef, layer)
	if err != nil {
		return fmt.Errorf("fetch sigstore bundle blob: %w", err)
	}
	raw, err := readCapped(rdr, maxSignaturePayloadBytes)
	_ = rdr.Close()
	if err != nil {
		return fmt.Errorf("read sigstore bundle blob: %w", err)
	}
	return verifySigstoreBundle(raw, imageDigest, verifier)
}

func verifySigstoreBundle(raw []byte, imageDigest string, verifier signature.Verifier) error {
	var b bundlepb.Bundle
	unmarshaler := protojson.UnmarshalOptions{DiscardUnknown: true}
	if err := unmarshaler.Unmarshal(raw, &b); err != nil {
		return fmt.Errorf("parse sigstore bundle: %w", err)
	}
	if b.MediaType != "" && !isSigstoreBundleMediaType(b.MediaType) {
		return fmt.Errorf("unsupported sigstore bundle media type %q", b.MediaType)
	}

	switch b.Content.(type) {
	case *bundlepb.Bundle_DsseEnvelope:
		return verifyBundleDSSE(b.GetDsseEnvelope(), b.GetVerificationMaterial(), imageDigest, verifier)
	case *bundlepb.Bundle_MessageSignature:
		return verifyBundleMessageSignature(b.GetMessageSignature(), b.GetVerificationMaterial(), imageDigest, verifier)
	default:
		return fmt.Errorf("sigstore bundle has neither dsseEnvelope nor messageSignature")
	}
}

func verifyBundleDSSE(
	env *dssepb.Envelope,
	material *bundlepb.VerificationMaterial,
	imageDigest string,
	verifier signature.Verifier,
) error {
	if env == nil || env.PayloadType == "" || len(env.Payload) == 0 {
		return fmt.Errorf("sigstore bundle dsseEnvelope is missing payload or payloadType")
	}
	if len(env.Signatures) == 0 {
		return fmt.Errorf("sigstore bundle dsseEnvelope has no signatures")
	}

	if err := verifyDSSEPayloadDigest(env.PayloadType, env.Payload, imageDigest); err != nil {
		return err
	}

	effectiveVerifier, err := resolveBundleVerifier(material, verifier)
	if err != nil {
		return err
	}

	pae := dssePAE(env.PayloadType, env.Payload)
	var lastErr error
	var nonEmptySigs int
	for _, s := range env.Signatures {
		if s == nil || len(s.Sig) == 0 {
			continue
		}
		nonEmptySigs++
		if effectiveVerifier == nil {
			return nil
		}
		if err := effectiveVerifier.VerifySignature(bytes.NewReader(s.Sig), bytes.NewReader(pae)); err != nil {
			lastErr = err
			continue
		}
		return nil
	}
	if nonEmptySigs == 0 {
		return fmt.Errorf("sigstore bundle dsseEnvelope contains only empty signatures")
	}
	if verifier == nil {
		return fmt.Errorf("signature does not match embedded certificate: %w", lastErr)
	}
	return fmt.Errorf("signature verification failed: %w", lastErr)
}

func verifyDSSEPayloadDigest(payloadType string, payload []byte, imageDigest string) error {
	switch payloadType {
	case inTotoPayloadType:
		var stmt inTotoStatement
		if err := json.Unmarshal(payload, &stmt); err != nil {
			return fmt.Errorf("parse in-toto statement: %w", err)
		}
		if stmt.Type != inTotoStatementTypeV1 && stmt.Type != inTotoStatementTypeV01 {
			return fmt.Errorf("unsupported in-toto statement type %q", stmt.Type)
		}
		if stmt.PredicateType != cosignSignPredicateType {
			return fmt.Errorf("%w: predicateType %q", errNotImageSignature, stmt.PredicateType)
		}
		expectedHex := strings.TrimPrefix(imageDigest, "sha256:")
		for _, subj := range stmt.Subject {
			if strings.EqualFold(subj.Digest["sha256"], expectedHex) {
				return nil
			}
		}
		return fmt.Errorf("sigstore bundle statement does not attest to digest %q", imageDigest)

	case simpleSigningPayloadType:
		var sp simpleSigningPayload
		if err := json.Unmarshal(payload, &sp); err != nil {
			return fmt.Errorf("parse signature payload: %w", err)
		}
		if sp.Critical.Image.DockerManifestDigest != imageDigest {
			return fmt.Errorf("signature payload digest %q does not match expected %q",
				sp.Critical.Image.DockerManifestDigest, imageDigest)
		}
		return nil

	default:
		return fmt.Errorf("%w: payloadType %q", errNotImageSignature, payloadType)
	}
}

func verifyBundleMessageSignature(
	ms *commonpb.MessageSignature,
	material *bundlepb.VerificationMaterial,
	imageDigest string,
	verifier signature.Verifier,
) error {
	if ms == nil || len(ms.Signature) == 0 {
		return fmt.Errorf("sigstore bundle messageSignature has no signature bytes")
	}
	md := ms.GetMessageDigest()
	if md == nil {
		return fmt.Errorf("sigstore bundle messageSignature is missing messageDigest")
	}
	if md.Algorithm != commonpb.HashAlgorithm_SHA2_256 {
		return fmt.Errorf("sigstore bundle messageSignature uses unsupported hash algorithm %s", md.Algorithm.String())
	}
	expectedHex := strings.TrimPrefix(imageDigest, "sha256:")
	expectedBytes, err := hex.DecodeString(expectedHex)
	if err != nil || len(expectedBytes) != sha256.Size {
		return fmt.Errorf("image digest %q is not a valid sha256 hex digest", imageDigest)
	}
	if !bytes.Equal(md.Digest, expectedBytes) {
		return fmt.Errorf("sigstore bundle messageDigest %q does not match expected %q",
			"sha256:"+hex.EncodeToString(md.Digest), imageDigest)
	}

	effectiveVerifier, err := resolveBundleVerifier(material, verifier)
	if err != nil {
		return err
	}
	if effectiveVerifier == nil {
		return nil
	}
	if err := effectiveVerifier.VerifySignature(
		bytes.NewReader(ms.Signature),
		nil,
		options.WithDigest(expectedBytes),
		options.WithCryptoSignerOpts(crypto.SHA256),
	); err != nil {
		if verifier == nil {
			return fmt.Errorf("signature does not match embedded certificate: %w", err)
		}
		return fmt.Errorf("signature verification failed: %w", err)
	}
	return nil
}

// resolveBundleVerifier returns verifier when a pinned public key was supplied;
// otherwise (presence/shape check mode) it extracts an embedded X.509 signing
// certificate from material, if any, so the signature can be self-checked
// against it. Returns (nil, nil) when neither a pinned key nor an embedded
// certificate is present (plain key-pair bundle).
func resolveBundleVerifier(material *bundlepb.VerificationMaterial, verifier signature.Verifier) (signature.Verifier, error) {
	if verifier != nil {
		return verifier, nil
	}
	certDER := embeddedBundleCertDER(material)
	if len(certDER) == 0 {
		return nil, nil
	}
	cert, err := x509.ParseCertificate(certDER)
	if err != nil {
		return nil, fmt.Errorf("parse embedded certificate: %w", err)
	}
	v, err := loadVerifierForPublicKey(cert.PublicKey)
	if err != nil {
		return nil, fmt.Errorf("load verifier for embedded certificate key: %w", err)
	}
	return v, nil
}

func embeddedBundleCertDER(material *bundlepb.VerificationMaterial) []byte {
	if material == nil {
		return nil
	}
	if cert := material.GetCertificate(); cert != nil && len(cert.RawBytes) > 0 {
		return cert.RawBytes
	}
	if chain := material.GetX509CertificateChain(); chain != nil && len(chain.Certificates) > 0 {
		if leaf := chain.Certificates[0]; leaf != nil && len(leaf.RawBytes) > 0 {
			return leaf.RawBytes
		}
	}
	return nil
}

// dssePAE computes the Dead Simple Signing Envelope Pre-Authentication
// Encoding: "DSSEv1 " + LEN(type) + " " + type + " " + LEN(payload) + " " + payload.
func dssePAE(payloadType string, payload []byte) []byte {
	header := fmt.Sprintf("DSSEv1 %d %s %d ", len(payloadType), payloadType, len(payload))
	out := make([]byte, len(header)+len(payload))
	copy(out, header)
	copy(out[len(header):], payload)
	return out
}

func readCapped(r io.Reader, maxBytes int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("payload exceeds maximum allowed size of %d bytes", maxBytes)
	}
	return data, nil
}
