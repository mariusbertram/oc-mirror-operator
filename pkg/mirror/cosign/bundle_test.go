package cosign

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	bundlepb "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	commonpb "github.com/sigstore/protobuf-specs/gen/pb-go/common/v1"
	dssepb "github.com/sigstore/protobuf-specs/gen/pb-go/dsse"
	"github.com/sigstore/sigstore/pkg/cryptoutils"
	"github.com/sigstore/sigstore/pkg/signature"
	sigdsse "github.com/sigstore/sigstore/pkg/signature/dsse"
	"github.com/sigstore/sigstore/pkg/signature/options"
	"google.golang.org/protobuf/encoding/protojson"

	mirrorclient "github.com/mariusbertram/oc-mirror-operator/pkg/mirror/client"
)

const (
	bundleV03MediaType = "application/vnd.dev.sigstore.bundle.v0.3+json"
	bundleV02MediaType = "application/vnd.dev.sigstore.bundle+json;version=0.2"
	spdxPredicateType  = "https://spdx.dev/Document"
	vexPredicateType   = "https://openvex.dev/ns/v0.2.0"
)

type referrerArtifact struct {
	artifactType  string
	layerMedia    string
	bundleBytes   []byte
	indexAnns     map[string]string
	manifestAnns  map[string]string
	onBlobFetched func()
}

type fakeDualRegistryOpts struct {
	imageDigest        string
	useReferrersAPI    bool // true: serve /v2/<repo>/referrers/<digest>; false: 404 there, serve sha256-<hex> index tag
	corruptFallbackTag bool // true: serve a non-index manifest at sha256-<hex> (GitLab #278)
	referrers          []referrerArtifact
	legacyLayers       []signatureLayer
	includeLegacyTag   bool
}

// fakeDualRegistry serves configurable OCI 1.1 referrers (via either the
// referrers API or the sha256-<hex> fallback tag) and/or a legacy
// sha256-<hex>.sig manifest from a single httptest server.
func fakeDualRegistry(t *testing.T, opts fakeDualRegistryOpts) string {
	t.Helper()

	emptyConfig := []byte(`{}`)
	emptyConfigDigest := fmt.Sprintf("sha256:%x", sha256.Sum256(emptyConfig))
	blobs := map[string][]byte{emptyConfigDigest: emptyConfig}
	blobCallbacks := map[string]func(){}
	manifests := map[string]struct {
		mediaType string
		body      []byte
		digest    string
	}{}

	indexDescs := make([]map[string]any, 0, len(opts.referrers))
	for _, art := range opts.referrers {
		at := art.artifactType
		if at == "" {
			at = bundleV03MediaType
		}
		lm := art.layerMedia
		if lm == "" {
			lm = at
		}

		layerDigest := fmt.Sprintf("sha256:%x", sha256.Sum256(art.bundleBytes))
		blobs[layerDigest] = art.bundleBytes
		if art.onBlobFetched != nil {
			blobCallbacks[layerDigest] = art.onBlobFetched
		}

		refManifestObj := map[string]any{
			"schemaVersion": 2,
			"mediaType":     "application/vnd.oci.image.manifest.v1+json",
			"artifactType":  at,
			"config": map[string]any{
				"mediaType": "application/vnd.oci.empty.v1+json",
				"digest":    emptyConfigDigest,
				"size":      len(emptyConfig),
			},
			"layers": []map[string]any{{
				"mediaType": lm,
				"digest":    layerDigest,
				"size":      len(art.bundleBytes),
			}},
			"subject": map[string]any{
				"mediaType": "application/vnd.oci.image.index.v1+json",
				"digest":    opts.imageDigest,
				"size":      123,
			},
		}
		if len(art.manifestAnns) > 0 {
			refManifestObj["annotations"] = art.manifestAnns
		}
		refManifestJSON, err := json.Marshal(refManifestObj)
		if err != nil {
			t.Fatalf("marshal referrer manifest: %v", err)
		}
		refManifestDigest := fmt.Sprintf("sha256:%x", sha256.Sum256(refManifestJSON))
		manifests[refManifestDigest] = struct {
			mediaType string
			body      []byte
			digest    string
		}{
			mediaType: "application/vnd.oci.image.manifest.v1+json",
			body:      refManifestJSON,
			digest:    refManifestDigest,
		}

		desc := map[string]any{
			"mediaType":    "application/vnd.oci.image.manifest.v1+json",
			"digest":       refManifestDigest,
			"size":         len(refManifestJSON),
			"artifactType": at,
		}
		if len(art.indexAnns) > 0 {
			desc["annotations"] = art.indexAnns
		}
		indexDescs = append(indexDescs, desc)
	}

	indexJSON, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.index.v1+json",
		"manifests":     indexDescs,
	})
	if err != nil {
		t.Fatalf("marshal referrers index: %v", err)
	}
	indexDigest := fmt.Sprintf("sha256:%x", sha256.Sum256(indexJSON))

	fallbackTag := "sha256-" + strings.TrimPrefix(opts.imageDigest, "sha256:")
	if opts.corruptFallbackTag {
		badBody, _ := json.Marshal(map[string]any{
			"schemaVersion": 2,
			"mediaType":     "application/vnd.oci.image.manifest.v1+json",
			"config": map[string]any{
				"mediaType": "application/vnd.oci.image.config.v1+json",
				"digest":    emptyConfigDigest,
				"size":      len(emptyConfig),
			},
			"layers": []any{},
		})
		manifests[fallbackTag] = struct {
			mediaType string
			body      []byte
			digest    string
		}{
			mediaType: "application/vnd.oci.image.manifest.v1+json",
			body:      badBody,
			digest:    fmt.Sprintf("sha256:%x", sha256.Sum256(badBody)),
		}
	} else if !opts.useReferrersAPI && len(opts.referrers) > 0 {
		manifests[fallbackTag] = struct {
			mediaType string
			body      []byte
			digest    string
		}{
			mediaType: "application/vnd.oci.image.index.v1+json",
			body:      indexJSON,
			digest:    indexDigest,
		}
	}

	if opts.includeLegacyTag {
		layerDescs := make([]map[string]any, 0, len(opts.legacyLayers))
		for _, l := range opts.legacyLayers {
			d := fmt.Sprintf("sha256:%x", sha256.Sum256(l.payload))
			blobs[d] = l.payload
			desc := map[string]any{
				"mediaType": simpleSigningPayloadType,
				"digest":    d,
				"size":      len(l.payload),
			}
			if !l.noAnnotate {
				anns := map[string]string{signatureAnnotationKey: l.sigB64}
				if l.certPEM != "" {
					anns[certificateAnnotationKey] = l.certPEM
				}
				desc["annotations"] = anns
			}
			layerDescs = append(layerDescs, desc)
		}
		sigManifestJSON, err := json.Marshal(map[string]any{
			"schemaVersion": 2,
			"mediaType":     "application/vnd.oci.image.manifest.v1+json",
			"config": map[string]any{
				"mediaType": "application/vnd.oci.image.config.v1+json",
				"digest":    emptyConfigDigest,
				"size":      len(emptyConfig),
			},
			"layers": layerDescs,
		})
		if err != nil {
			t.Fatalf("marshal legacy sig manifest: %v", err)
		}
		sigTag := fallbackTag + ".sig"
		manifests[sigTag] = struct {
			mediaType string
			body      []byte
			digest    string
		}{
			mediaType: "application/vnd.oci.image.manifest.v1+json",
			body:      sigManifestJSON,
			digest:    fmt.Sprintf("sha256:%x", sha256.Sum256(sigManifestJSON)),
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc(v2PingPath, func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case path == v2PingPath || path == v2BasePath:
			w.WriteHeader(http.StatusOK)
		case strings.Contains(path, "/referrers/"):
			if !opts.useReferrersAPI {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.oci.image.index.v1+json")
			w.Header().Set("Docker-Content-Digest", indexDigest)
			_, _ = w.Write(indexJSON)
		case strings.Contains(path, "/manifests/"):
			idx := strings.LastIndex(path, "/manifests/")
			refKey := path[idx+len("/manifests/"):]
			if m, ok := manifests[refKey]; ok {
				w.Header().Set("Content-Type", m.mediaType)
				w.Header().Set("Docker-Content-Digest", m.digest)
				_, _ = w.Write(m.body)
				return
			}
			http.NotFound(w, r)
		case strings.Contains(path, "/blobs/"):
			idx := strings.LastIndex(path, "/blobs/")
			digestKey := path[idx+len("/blobs/"):]
			if content, ok := blobs[digestKey]; ok {
				if cb := blobCallbacks[digestKey]; cb != nil {
					cb()
				}
				_, _ = w.Write(content)
				return
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

func generateTestCertDER(t *testing.T, priv *ecdsa.PrivateKey) []byte {
	t.Helper()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "cosign-v3-test-signer"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	return der
}

func buildInTotoStatement(t *testing.T, imageDigest, predicateType string) []byte {
	t.Helper()
	stmt := map[string]any{
		"_type": inTotoStatementTypeV1,
		"subject": []map[string]any{{
			"name": "example/repo",
			"digest": map[string]string{
				"sha256": strings.TrimPrefix(imageDigest, "sha256:"),
			},
		}},
		"predicateType": predicateType,
		"predicate":     map[string]any{},
	}
	b, err := json.Marshal(stmt)
	if err != nil {
		t.Fatalf("marshal in-toto statement: %v", err)
	}
	return b
}

func buildDSSEBundle(
	t *testing.T,
	mediaType string,
	signer signature.Signer,
	payloadType string,
	payload []byte,
	material *bundlepb.VerificationMaterial,
) []byte {
	t.Helper()
	// Sign using upstream sigstore's dsse.WrapSigner so tests cross-check our
	// PAE implementation against upstream sigstore byte-for-byte.
	wrapped := sigdsse.WrapSigner(signer, payloadType)
	envJSON, err := wrapped.SignMessage(bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("sign DSSE envelope: %v", err)
	}
	var env dssepb.Envelope
	if err := protojson.Unmarshal(envJSON, &env); err != nil {
		t.Fatalf("unmarshal signed DSSE envelope: %v", err)
	}
	b := &bundlepb.Bundle{
		MediaType:            mediaType,
		VerificationMaterial: material,
		Content:              &bundlepb.Bundle_DsseEnvelope{DsseEnvelope: &env},
	}
	raw, err := protojson.Marshal(b)
	if err != nil {
		t.Fatalf("marshal sigstore bundle: %v", err)
	}
	return raw
}

func buildMessageSignatureBundle(
	t *testing.T,
	signer signature.Signer,
	imageDigest string,
	alg commonpb.HashAlgorithm,
	material *bundlepb.VerificationMaterial,
) []byte {
	t.Helper()
	digestBytes, err := hex.DecodeString(strings.TrimPrefix(imageDigest, "sha256:"))
	if err != nil {
		t.Fatalf("decode hex digest: %v", err)
	}
	sig, err := signer.SignMessage(nil, options.WithDigest(digestBytes), options.WithCryptoSignerOpts(crypto.SHA256))
	if err != nil {
		t.Fatalf("sign digest: %v", err)
	}
	b := &bundlepb.Bundle{
		MediaType:            bundleV03MediaType,
		VerificationMaterial: material,
		Content: &bundlepb.Bundle_MessageSignature{
			MessageSignature: &commonpb.MessageSignature{
				MessageDigest: &commonpb.HashOutput{
					Algorithm: alg,
					Digest:    digestBytes,
				},
				Signature: sig,
			},
		},
	}
	raw, err := protojson.Marshal(b)
	if err != nil {
		t.Fatalf("marshal messageSignature bundle: %v", err)
	}
	return raw
}

func ecdsaSigner(t *testing.T, priv *ecdsa.PrivateKey, hf crypto.Hash) signature.Signer {
	t.Helper()
	s, err := signature.LoadECDSASigner(priv, hf)
	if err != nil {
		t.Fatalf("load ECDSA signer: %v", err)
	}
	return s
}

func TestCosignV3_DSSE_ReferrersAPI_And_FallbackTag(t *testing.T) {
	t.Parallel()
	priv, pubPEM := generateTestKeyPair(t)
	signer := ecdsaSigner(t, priv, crypto.SHA256)

	sigBundle := buildDSSEBundle(
		t,
		bundleV03MediaType,
		signer,
		inTotoPayloadType,
		buildInTotoStatement(t, testImageDigest, cosignSignPredicateType),
		&bundlepb.VerificationMaterial{
			Content: &bundlepb.VerificationMaterial_PublicKey{
				PublicKey: &commonpb.PublicKeyIdentifier{Hint: "test-key"},
			},
		},
	)
	spdxBundle := buildDSSEBundle(
		t,
		bundleV03MediaType,
		signer,
		inTotoPayloadType,
		buildInTotoStatement(t, testImageDigest, spdxPredicateType),
		nil,
	)
	vexBundle := buildDSSEBundle(
		t,
		bundleV03MediaType,
		signer,
		inTotoPayloadType,
		buildInTotoStatement(t, testImageDigest, vexPredicateType),
		nil,
	)

	cases := []struct {
		name            string
		useReferrersAPI bool
		annotateIndex   bool
	}{
		{name: "referrers API with annotations", useReferrersAPI: true, annotateIndex: true},
		{name: "referrers API without annotations", useReferrersAPI: true, annotateIndex: false},
		{name: "fallback tag with annotations", useReferrersAPI: false, annotateIndex: true},
		{name: "fallback tag without annotations", useReferrersAPI: false, annotateIndex: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var spdxFetches atomic.Int32
			spdxArt := referrerArtifact{
				bundleBytes: spdxBundle,
				onBlobFetched: func() {
					spdxFetches.Add(1)
				},
			}
			vexArt := referrerArtifact{bundleBytes: vexBundle}
			sigArt := referrerArtifact{bundleBytes: sigBundle}
			if tc.annotateIndex {
				spdxArt.indexAnns = map[string]string{bundlePredicateTypeAnnotation: spdxPredicateType}
				vexArt.indexAnns = map[string]string{bundlePredicateTypeAnnotation: vexPredicateType}
				sigArt.indexAnns = map[string]string{bundlePredicateTypeAnnotation: cosignSignPredicateType}
			}

			// Put attestations BEFORE the signature so we verify they are
			// skipped and do not stop discovery of the actual signature bundle.
			host := fakeDualRegistry(t, fakeDualRegistryOpts{
				imageDigest:     testImageDigest,
				useReferrersAPI: tc.useReferrersAPI,
				referrers:       []referrerArtifact{spdxArt, vexArt, sigArt},
			})
			client := mirrorclient.NewMirrorClient([]string{host}, "")

			if err := VerifyImageSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest, pubPEM); err != nil {
				t.Fatalf("VerifyImageSignature failed: %v", err)
			}
			if err := HasValidSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest); err != nil {
				t.Fatalf("HasValidSignature failed: %v", err)
			}
			if tc.annotateIndex && spdxFetches.Load() != 0 {
				t.Errorf("expected annotated SPDX attestation blob not to be fetched, got %d fetches", spdxFetches.Load())
			}
		})
	}
}

func TestCosignV3_AttestationsOnly_Rejected(t *testing.T) {
	t.Parallel()
	priv, pubPEM := generateTestKeyPair(t)
	signer := ecdsaSigner(t, priv, crypto.SHA256)

	spdxBundle := buildDSSEBundle(t, bundleV03MediaType, signer, inTotoPayloadType,
		buildInTotoStatement(t, testImageDigest, spdxPredicateType), nil)
	vexBundle := buildDSSEBundle(t, bundleV03MediaType, signer, inTotoPayloadType,
		buildInTotoStatement(t, testImageDigest, vexPredicateType), nil)

	for _, annotated := range []bool{true, false} {
		name := "unannotated"
		if annotated {
			name = "annotated"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			spdxArt := referrerArtifact{bundleBytes: spdxBundle}
			vexArt := referrerArtifact{bundleBytes: vexBundle}
			if annotated {
				spdxArt.indexAnns = map[string]string{bundlePredicateTypeAnnotation: spdxPredicateType}
				vexArt.indexAnns = map[string]string{bundlePredicateTypeAnnotation: vexPredicateType}
			}
			host := fakeDualRegistry(t, fakeDualRegistryOpts{
				imageDigest:     testImageDigest,
				useReferrersAPI: true,
				referrers:       []referrerArtifact{spdxArt, vexArt},
			})
			client := mirrorclient.NewMirrorClient([]string{host}, "")

			if err := VerifyImageSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest, pubPEM); err == nil {
				t.Fatal("expected VerifyImageSignature to reject attestation-only referrers")
			}
			if err := HasValidSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest); err == nil {
				t.Fatal("expected HasValidSignature to reject attestation-only referrers")
			}
		})
	}
}

func TestCosignV3_DSSE_EmbeddedCertificate_HasValidSignature(t *testing.T) {
	t.Parallel()
	priv, pubPEM := generateTestKeyPair(t)
	otherPriv, _ := generateTestKeyPair(t)
	signer := ecdsaSigner(t, priv, crypto.SHA256)
	stmt := buildInTotoStatement(t, testImageDigest, cosignSignPredicateType)

	t.Run("v0.3 matching certificate", func(t *testing.T) {
		t.Parallel()
		certDER := generateTestCertDER(t, priv)
		bundleBytes := buildDSSEBundle(t, bundleV03MediaType, signer, inTotoPayloadType, stmt, &bundlepb.VerificationMaterial{
			Content: &bundlepb.VerificationMaterial_Certificate{
				Certificate: &commonpb.X509Certificate{RawBytes: certDER},
			},
		})
		host := fakeDualRegistry(t, fakeDualRegistryOpts{
			imageDigest:     testImageDigest,
			useReferrersAPI: true,
			referrers:       []referrerArtifact{{bundleBytes: bundleBytes}},
		})
		client := mirrorclient.NewMirrorClient([]string{host}, "")

		if err := HasValidSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest); err != nil {
			t.Fatalf("expected matching embedded cert to pass HasValidSignature, got: %v", err)
		}
		if err := VerifyImageSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest, pubPEM); err != nil {
			t.Fatalf("expected pinned public key matching cert key to pass VerifyImageSignature, got: %v", err)
		}
	})

	t.Run("v0.2 matching certificate chain", func(t *testing.T) {
		t.Parallel()
		certDER := generateTestCertDER(t, priv)
		bundleBytes := buildDSSEBundle(t, bundleV02MediaType, signer, inTotoPayloadType, stmt, &bundlepb.VerificationMaterial{
			Content: &bundlepb.VerificationMaterial_X509CertificateChain{
				X509CertificateChain: &commonpb.X509CertificateChain{
					Certificates: []*commonpb.X509Certificate{{RawBytes: certDER}},
				},
			},
		})
		host := fakeDualRegistry(t, fakeDualRegistryOpts{
			imageDigest:     testImageDigest,
			useReferrersAPI: true,
			referrers: []referrerArtifact{{
				artifactType: bundleV02MediaType,
				bundleBytes:  bundleBytes,
			}},
		})
		client := mirrorclient.NewMirrorClient([]string{host}, "")

		if err := HasValidSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest); err != nil {
			t.Fatalf("expected v0.2 cert chain bundle to pass HasValidSignature, got: %v", err)
		}
	})

	t.Run("mismatched embedded certificate", func(t *testing.T) {
		t.Parallel()
		otherCertDER := generateTestCertDER(t, otherPriv)
		bundleBytes := buildDSSEBundle(t, bundleV03MediaType, signer, inTotoPayloadType, stmt, &bundlepb.VerificationMaterial{
			Content: &bundlepb.VerificationMaterial_Certificate{
				Certificate: &commonpb.X509Certificate{RawBytes: otherCertDER},
			},
		})
		host := fakeDualRegistry(t, fakeDualRegistryOpts{
			imageDigest:     testImageDigest,
			useReferrersAPI: true,
			referrers:       []referrerArtifact{{bundleBytes: bundleBytes}},
		})
		client := mirrorclient.NewMirrorClient([]string{host}, "")

		err := HasValidSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest)
		if err == nil {
			t.Fatal("expected error for mismatched embedded certificate")
		}
		if !strings.Contains(err.Error(), "embedded certificate") {
			t.Errorf("expected embedded certificate error, got: %v", err)
		}
	})

	t.Run("malformed embedded certificate DER", func(t *testing.T) {
		t.Parallel()
		bundleBytes := buildDSSEBundle(t, bundleV03MediaType, signer, inTotoPayloadType, stmt, &bundlepb.VerificationMaterial{
			Content: &bundlepb.VerificationMaterial_Certificate{
				Certificate: &commonpb.X509Certificate{RawBytes: []byte("not-valid-der")},
			},
		})
		host := fakeDualRegistry(t, fakeDualRegistryOpts{
			imageDigest:     testImageDigest,
			useReferrersAPI: true,
			referrers:       []referrerArtifact{{bundleBytes: bundleBytes}},
		})
		client := mirrorclient.NewMirrorClient([]string{host}, "")

		err := HasValidSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest)
		if err == nil {
			t.Fatal("expected error for malformed embedded certificate")
		}
		if !strings.Contains(err.Error(), "parse embedded certificate") {
			t.Errorf("unexpected error: %v", err)
		}
	})
}

func TestCosignV3_DSSE_SimpleSigningPayload(t *testing.T) {
	t.Parallel()
	priv, pubPEM := generateTestKeyPair(t)
	signer := ecdsaSigner(t, priv, crypto.SHA256)

	bundleBytes := buildDSSEBundle(t, bundleV03MediaType, signer, simpleSigningPayloadType, buildPayload(t, testImageDigest), nil)
	host := fakeDualRegistry(t, fakeDualRegistryOpts{
		imageDigest:     testImageDigest,
		useReferrersAPI: true,
		referrers:       []referrerArtifact{{bundleBytes: bundleBytes}},
	})
	client := mirrorclient.NewMirrorClient([]string{host}, "")

	if err := VerifyImageSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest, pubPEM); err != nil {
		t.Fatalf("VerifyImageSignature failed: %v", err)
	}
	if err := HasValidSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest); err != nil {
		t.Fatalf("HasValidSignature failed: %v", err)
	}
}

func TestCosignV3_MessageSignature(t *testing.T) {
	t.Parallel()
	priv, pubPEM := generateTestKeyPair(t)
	_, wrongPubPEM := generateTestKeyPair(t)
	signer := ecdsaSigner(t, priv, crypto.SHA256)

	t.Run("valid key pair and embedded cert", func(t *testing.T) {
		t.Parallel()
		certDER := generateTestCertDER(t, priv)
		bundleBytes := buildMessageSignatureBundle(t, signer, testImageDigest, commonpb.HashAlgorithm_SHA2_256, &bundlepb.VerificationMaterial{
			Content: &bundlepb.VerificationMaterial_Certificate{
				Certificate: &commonpb.X509Certificate{RawBytes: certDER},
			},
		})
		host := fakeDualRegistry(t, fakeDualRegistryOpts{
			imageDigest:     testImageDigest,
			useReferrersAPI: false, // exercise fallback tag here too
			referrers:       []referrerArtifact{{bundleBytes: bundleBytes}},
		})
		client := mirrorclient.NewMirrorClient([]string{host}, "")

		if err := VerifyImageSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest, pubPEM); err != nil {
			t.Fatalf("VerifyImageSignature failed: %v", err)
		}
		if err := HasValidSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest); err != nil {
			t.Fatalf("HasValidSignature failed: %v", err)
		}
		if err := VerifyImageSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest, wrongPubPEM); err == nil {
			t.Fatal("expected wrong public key to fail VerifyImageSignature")
		}
	})

	t.Run("mismatched digest rejected", func(t *testing.T) {
		t.Parallel()
		bundleBytes := buildMessageSignatureBundle(t, signer, testOtherImageDigest, commonpb.HashAlgorithm_SHA2_256, nil)
		host := fakeDualRegistry(t, fakeDualRegistryOpts{
			imageDigest:     testImageDigest,
			useReferrersAPI: true,
			referrers:       []referrerArtifact{{bundleBytes: bundleBytes}},
		})
		client := mirrorclient.NewMirrorClient([]string{host}, "")

		if err := VerifyImageSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest, pubPEM); err == nil {
			t.Fatal("expected mismatched digest to fail VerifyImageSignature")
		}
		if err := HasValidSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest); err == nil {
			t.Fatal("expected mismatched digest to fail HasValidSignature")
		}
	})

	t.Run("unsupported hash algorithm rejected", func(t *testing.T) {
		t.Parallel()
		bundleBytes := buildMessageSignatureBundle(t, signer, testImageDigest, commonpb.HashAlgorithm_SHA2_384, nil)
		host := fakeDualRegistry(t, fakeDualRegistryOpts{
			imageDigest:     testImageDigest,
			useReferrersAPI: true,
			referrers:       []referrerArtifact{{bundleBytes: bundleBytes}},
		})
		client := mirrorclient.NewMirrorClient([]string{host}, "")

		if err := VerifyImageSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest, pubPEM); err == nil {
			t.Fatal("expected unsupported hash algorithm to fail")
		}
	})
}

func TestCosignV3_NegativeCases(t *testing.T) {
	t.Parallel()
	priv, pubPEM := generateTestKeyPair(t)
	_, wrongPubPEM := generateTestKeyPair(t)
	signer := ecdsaSigner(t, priv, crypto.SHA256)

	t.Run("wrong key reports referrer failure", func(t *testing.T) {
		t.Parallel()
		bundleBytes := buildDSSEBundle(t, bundleV03MediaType, signer, inTotoPayloadType,
			buildInTotoStatement(t, testImageDigest, cosignSignPredicateType), nil)
		host := fakeDualRegistry(t, fakeDualRegistryOpts{
			imageDigest:     testImageDigest,
			useReferrersAPI: true,
			referrers:       []referrerArtifact{{bundleBytes: bundleBytes}},
		})
		client := mirrorclient.NewMirrorClient([]string{host}, "")

		err := VerifyImageSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest, wrongPubPEM)
		if err == nil {
			t.Fatal("expected error for wrong key")
		}
		if !strings.Contains(err.Error(), "signature verification failed") {
			t.Errorf("expected signature verification error, got: %v", err)
		}
	})

	t.Run("different subject digest rejected", func(t *testing.T) {
		t.Parallel()
		bundleBytes := buildDSSEBundle(t, bundleV03MediaType, signer, inTotoPayloadType,
			buildInTotoStatement(t, testOtherImageDigest, cosignSignPredicateType), nil)
		host := fakeDualRegistry(t, fakeDualRegistryOpts{
			imageDigest:     testImageDigest,
			useReferrersAPI: true,
			referrers:       []referrerArtifact{{bundleBytes: bundleBytes}},
		})
		client := mirrorclient.NewMirrorClient([]string{host}, "")

		if err := VerifyImageSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest, pubPEM); err == nil {
			t.Fatal("expected error when statement digest differs")
		}
		if err := HasValidSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest); err == nil {
			t.Fatal("expected HasValidSignature error when statement digest differs")
		}
	})

	t.Run("malformed bundle JSON rejected", func(t *testing.T) {
		t.Parallel()
		host := fakeDualRegistry(t, fakeDualRegistryOpts{
			imageDigest:     testImageDigest,
			useReferrersAPI: true,
			referrers:       []referrerArtifact{{bundleBytes: []byte("{not-json")}},
		})
		client := mirrorclient.NewMirrorClient([]string{host}, "")

		err := VerifyImageSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest, pubPEM)
		if err == nil || !strings.Contains(err.Error(), "parse sigstore bundle") {
			t.Fatalf("expected parse sigstore bundle error, got: %v", err)
		}
	})

	t.Run("oversized bundle rejected", func(t *testing.T) {
		t.Parallel()
		oversized := bytes.Repeat([]byte("a"), int(maxSignaturePayloadBytes)+10)
		host := fakeDualRegistry(t, fakeDualRegistryOpts{
			imageDigest:     testImageDigest,
			useReferrersAPI: true,
			referrers:       []referrerArtifact{{bundleBytes: oversized}},
		})
		client := mirrorclient.NewMirrorClient([]string{host}, "")

		err := HasValidSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest)
		if err == nil || !strings.Contains(err.Error(), "exceeds maximum allowed size") {
			t.Fatalf("expected size cap error, got: %v", err)
		}
	})

	t.Run("non-sigstore referrer ignored", func(t *testing.T) {
		t.Parallel()
		host := fakeDualRegistry(t, fakeDualRegistryOpts{
			imageDigest:     testImageDigest,
			useReferrersAPI: true,
			referrers: []referrerArtifact{{
				artifactType: "application/vnd.example.custom+json",
				bundleBytes:  []byte(`{"irrelevant":true}`),
			}},
		})
		client := mirrorclient.NewMirrorClient([]string{host}, "")

		if err := HasValidSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest); err == nil {
			t.Fatal("expected error when only non-sigstore referrers exist")
		}
	})
}

func TestCosignV3_KeyAlgorithms(t *testing.T) {
	t.Parallel()
	stmt := buildInTotoStatement(t, testImageDigest, cosignSignPredicateType)

	t.Run("ECDSA P-384", func(t *testing.T) {
		priv, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
		if err != nil {
			t.Fatalf("generate P-384 key: %v", err)
		}
		pubPEM, err := cryptoutils.MarshalPublicKeyToPEM(&priv.PublicKey)
		if err != nil {
			t.Fatalf("marshal P-384 pubkey: %v", err)
		}
		bundleBytes := buildDSSEBundle(t, bundleV03MediaType, ecdsaSigner(t, priv, crypto.SHA384), inTotoPayloadType, stmt, nil)
		host := fakeDualRegistry(t, fakeDualRegistryOpts{
			imageDigest:     testImageDigest,
			useReferrersAPI: true,
			referrers:       []referrerArtifact{{bundleBytes: bundleBytes}},
		})
		client := mirrorclient.NewMirrorClient([]string{host}, "")
		if err := VerifyImageSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest, pubPEM); err != nil {
			t.Fatalf("P-384 VerifyImageSignature failed: %v", err)
		}
	})

	t.Run("RSA 2048", func(t *testing.T) {
		priv, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatalf("generate RSA key: %v", err)
		}
		pubPEM, err := cryptoutils.MarshalPublicKeyToPEM(&priv.PublicKey)
		if err != nil {
			t.Fatalf("marshal RSA pubkey: %v", err)
		}
		signer, err := signature.LoadRSAPKCS1v15Signer(priv, crypto.SHA256)
		if err != nil {
			t.Fatalf("load RSA signer: %v", err)
		}
		bundleBytes := buildDSSEBundle(t, bundleV03MediaType, signer, inTotoPayloadType, stmt, nil)
		host := fakeDualRegistry(t, fakeDualRegistryOpts{
			imageDigest:     testImageDigest,
			useReferrersAPI: true,
			referrers:       []referrerArtifact{{bundleBytes: bundleBytes}},
		})
		client := mirrorclient.NewMirrorClient([]string{host}, "")
		if err := VerifyImageSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest, pubPEM); err != nil {
			t.Fatalf("RSA VerifyImageSignature failed: %v", err)
		}
	})

	t.Run("Ed25519", func(t *testing.T) {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("generate Ed25519 key: %v", err)
		}
		pubPEM, err := cryptoutils.MarshalPublicKeyToPEM(pub)
		if err != nil {
			t.Fatalf("marshal Ed25519 pubkey: %v", err)
		}
		signer, err := signature.LoadED25519Signer(priv)
		if err != nil {
			t.Fatalf("load Ed25519 signer: %v", err)
		}
		bundleBytes := buildDSSEBundle(t, bundleV03MediaType, signer, inTotoPayloadType, stmt, nil)
		host := fakeDualRegistry(t, fakeDualRegistryOpts{
			imageDigest:     testImageDigest,
			useReferrersAPI: true,
			referrers:       []referrerArtifact{{bundleBytes: bundleBytes}},
		})
		client := mirrorclient.NewMirrorClient([]string{host}, "")
		if err := VerifyImageSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest, pubPEM); err != nil {
			t.Fatalf("Ed25519 VerifyImageSignature failed: %v", err)
		}
	})
}

func TestCosign_DualFormatFixture(t *testing.T) {
	t.Parallel()
	privA, pubPEMA := generateTestKeyPair(t)
	privB, pubPEMB := generateTestKeyPair(t)
	_, pubPEMC := generateTestKeyPair(t)

	// Fixture holds BOTH a cosign v3 referrer bundle (signed by key A) AND a
	// legacy sha256-<hex>.sig tag (signed by key B), plus an SPDX attestation.
	v3Bundle := buildDSSEBundle(t, bundleV03MediaType, ecdsaSigner(t, privA, crypto.SHA256), inTotoPayloadType,
		buildInTotoStatement(t, testImageDigest, cosignSignPredicateType), nil)
	spdxBundle := buildDSSEBundle(t, bundleV03MediaType, ecdsaSigner(t, privA, crypto.SHA256), inTotoPayloadType,
		buildInTotoStatement(t, testImageDigest, spdxPredicateType), nil)

	legacyPayload := buildPayload(t, testImageDigest)
	legacySigB64 := base64.StdEncoding.EncodeToString(signPayload(t, privB, legacyPayload))

	host := fakeDualRegistry(t, fakeDualRegistryOpts{
		imageDigest:      testImageDigest,
		useReferrersAPI:  false,
		referrers:        []referrerArtifact{{bundleBytes: spdxBundle}, {bundleBytes: v3Bundle}},
		includeLegacyTag: true,
		legacyLayers:     []signatureLayer{{payload: legacyPayload, sigB64: legacySigB64}},
	})
	client := mirrorclient.NewMirrorClient([]string{host}, "")

	t.Run("matches v3 referrer key", func(t *testing.T) {
		if err := VerifyImageSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest, pubPEMA); err != nil {
			t.Fatalf("expected key A to verify via v3 referrer bundle, got: %v", err)
		}
	})

	t.Run("falls back to legacy .sig key", func(t *testing.T) {
		if err := VerifyImageSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest, pubPEMB); err != nil {
			t.Fatalf("expected key B to verify via legacy .sig fallback, got: %v", err)
		}
	})

	t.Run("presence check succeeds", func(t *testing.T) {
		if err := HasValidSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest); err != nil {
			t.Fatalf("expected HasValidSignature to succeed on dual-format fixture, got: %v", err)
		}
	})

	t.Run("unknown key fails with both errors", func(t *testing.T) {
		err := VerifyImageSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest, pubPEMC)
		if err == nil {
			t.Fatal("expected error for key C matching neither format")
		}
		if !strings.Contains(err.Error(), "referrers") || !strings.Contains(err.Error(), ".sig") {
			t.Errorf("expected error mentioning both referrers and .sig, got: %v", err)
		}
	})

	t.Run("corrupt fallback tag falls back to legacy .sig", func(t *testing.T) {
		corruptHost := fakeDualRegistry(t, fakeDualRegistryOpts{
			imageDigest:        testImageDigest,
			useReferrersAPI:    false,
			corruptFallbackTag: true,
			includeLegacyTag:   true,
			legacyLayers:       []signatureLayer{{payload: legacyPayload, sigB64: legacySigB64}},
		})
		corruptClient := mirrorclient.NewMirrorClient([]string{corruptHost}, "")
		if err := VerifyImageSignature(context.Background(), corruptClient, corruptHost+"/example/repo:v1", testImageDigest, pubPEMB); err != nil {
			t.Fatalf("expected fallback to legacy .sig when referrers tag is not an OCI index, got: %v", err)
		}
		if err := HasValidSignature(context.Background(), corruptClient, corruptHost+"/example/repo:v1", testImageDigest); err != nil {
			t.Fatalf("expected HasValidSignature fallback to legacy .sig, got: %v", err)
		}
	})
}
