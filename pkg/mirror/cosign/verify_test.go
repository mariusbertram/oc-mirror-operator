package cosign

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sigstore/sigstore/pkg/cryptoutils"
	"github.com/sigstore/sigstore/pkg/signature"

	mirrorclient "github.com/mariusbertram/oc-mirror-operator/pkg/mirror/client"
)

const (
	testImageDigest      = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	testOtherImageDigest = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
)

// v2PingPath and v2BasePath are the registry v2 API base paths used as a
// liveness ping by both regclient and the fake registries below.
const (
	v2PingPath = "/v2/"
	v2BasePath = "/v2"
)

func generateTestKeyPair(t *testing.T) (*ecdsa.PrivateKey, []byte) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	pemBytes, err := cryptoutils.MarshalPublicKeyToPEM(&priv.PublicKey)
	if err != nil {
		t.Fatalf("marshal public key: %v", err)
	}
	return priv, pemBytes
}

func signPayload(t *testing.T, priv *ecdsa.PrivateKey, payload []byte) []byte {
	t.Helper()
	signer, err := signature.LoadECDSASigner(priv, crypto.SHA256)
	if err != nil {
		t.Fatalf("load signer: %v", err)
	}
	sig, err := signer.SignMessage(bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("sign payload: %v", err)
	}
	return sig
}

// buildPayload builds a "simple signing" payload attesting to digest.
func buildPayload(t *testing.T, digest string) []byte {
	t.Helper()
	p := map[string]interface{}{
		"critical": map[string]interface{}{
			"identity": map[string]interface{}{"docker-reference": "example/repo"},
			"image":    map[string]interface{}{"docker-manifest-digest": digest},
			"type":     "cosign container image signature",
		},
		"optional": map[string]interface{}{},
	}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	return b
}

// generateTestCert creates a minimal self-signed certificate for pub, signed
// by priv, PEM-encoded — for testing the keyless-flow embedded-certificate
// path of HasValidSignature.
func generateTestCert(t *testing.T, priv *ecdsa.PrivateKey) []byte {
	t.Helper()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test-signer"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse certificate: %v", err)
	}
	pemBytes, err := cryptoutils.MarshalCertificateToPEM(cert)
	if err != nil {
		t.Fatalf("marshal certificate to PEM: %v", err)
	}
	return pemBytes
}

// signatureLayer describes a single layer to serve in the fake signature
// manifest.
type signatureLayer struct {
	payload    []byte
	sigB64     string
	certPEM    string // non-empty to simulate the keyless (Fulcio) flow
	noAnnotate bool   // if true, omit the signature annotation entirely
}

// fakeSignatureRegistry serves a cosign signature manifest at
// <repo>:sha256-<hex(imageDigest)>.sig containing the given layers, and
// returns the registry host (no scheme).
//
//nolint:unparam
func fakeSignatureRegistry(t *testing.T, imageDigest string, layers []signatureLayer) string {
	t.Helper()

	configJSON := []byte(`{}`)
	configDigest := fmt.Sprintf("sha256:%x", sha256.Sum256(configJSON))

	blobs := map[string][]byte{configDigest: configJSON}
	layerDescs := make([]map[string]interface{}, 0, len(layers))
	for _, l := range layers {
		digest := fmt.Sprintf("sha256:%x", sha256.Sum256(l.payload))
		blobs[digest] = l.payload
		desc := map[string]interface{}{
			"mediaType": "application/vnd.dev.cosign.simplesigning.v1+json",
			"digest":    digest,
			"size":      len(l.payload),
		}
		if !l.noAnnotate {
			annotations := map[string]string{signatureAnnotationKey: l.sigB64}
			if l.certPEM != "" {
				annotations[certificateAnnotationKey] = l.certPEM
			}
			desc["annotations"] = annotations
		}
		layerDescs = append(layerDescs, desc)
	}

	manifestJSON, err := json.Marshal(map[string]interface{}{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.manifest.v1+json",
		"config": map[string]interface{}{
			"mediaType": "application/vnd.oci.image.config.v1+json",
			"digest":    configDigest,
			"size":      len(configJSON),
		},
		"layers": layerDescs,
	})
	if err != nil {
		t.Fatalf("marshal manifest: %v", err)
	}
	manifestDigest := fmt.Sprintf("sha256:%x", sha256.Sum256(manifestJSON))
	sigTag := "sha256-" + strings.TrimPrefix(imageDigest, "sha256:") + ".sig"

	mux := http.NewServeMux()
	mux.HandleFunc(v2PingPath, func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case path == v2PingPath || path == v2BasePath:
			w.WriteHeader(http.StatusOK)
		case strings.Contains(path, "/manifests/"+sigTag):
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			w.Header().Set("Docker-Content-Digest", manifestDigest)
			_, _ = w.Write(manifestJSON)
		case strings.Contains(path, "/manifests/"):
			http.NotFound(w, r)
		case strings.Contains(path, "/blobs/"):
			for digest, content := range blobs {
				if strings.Contains(path, digest) {
					_, _ = w.Write(content)
					return
				}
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

// fakeManifestListSignatureRegistry serves an OCI manifest list (rather than
// an image manifest) at the ".sig" tag — GetLayers() errors for this media
// type, exercising the "get signature layers" failure branch.
func fakeManifestListSignatureRegistry(t *testing.T, imageDigest string) string {
	t.Helper()

	manifestJSON, err := json.Marshal(map[string]interface{}{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.index.v1+json",
		"manifests":     []interface{}{},
	})
	if err != nil {
		t.Fatalf("marshal index: %v", err)
	}
	manifestDigest := fmt.Sprintf("sha256:%x", sha256.Sum256(manifestJSON))
	sigTag := "sha256-" + strings.TrimPrefix(imageDigest, "sha256:") + ".sig"

	mux := http.NewServeMux()
	mux.HandleFunc(v2PingPath, func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case path == v2PingPath || path == v2BasePath:
			w.WriteHeader(http.StatusOK)
		case strings.Contains(path, "/manifests/"+sigTag):
			w.Header().Set("Content-Type", "application/vnd.oci.image.index.v1+json")
			w.Header().Set("Docker-Content-Digest", manifestDigest)
			_, _ = w.Write(manifestJSON)
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

// generateUnsupportedKeyTypePEM returns a PEM-encoded public key of a type
// (X25519) that crypto/x509 can marshal but sigstore's LoadVerifier does not
// support (only RSA/ECDSA/Ed25519) — exercising the "unsupported public key
// type" branch without needing a full DSA cert/key implementation.
func generateUnsupportedKeyTypePEM(t *testing.T) []byte {
	t.Helper()
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate X25519 key: %v", err)
	}
	der, err := x509.MarshalPKIXPublicKey(priv.PublicKey())
	if err != nil {
		t.Fatalf("marshal public key: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
}

func TestVerifyImageSignature_UnsupportedPublicKeyType(t *testing.T) {
	pubPEM := generateUnsupportedKeyTypePEM(t)
	client := mirrorclient.NewMirrorClient(nil, "")
	err := VerifyImageSignature(context.Background(), client, "registry.example.com/example/repo:v1", testImageDigest, pubPEM)
	if err == nil {
		t.Fatal("expected error for a public key type LoadVerifier does not support")
	}
	if !strings.Contains(err.Error(), "load verifier") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestVerifyImageSignature_GetLayersError(t *testing.T) {
	_, pubPEM := generateTestKeyPair(t)
	host := fakeManifestListSignatureRegistry(t, testImageDigest)
	client := mirrorclient.NewMirrorClient([]string{host}, "")

	err := VerifyImageSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest, pubPEM)
	if err == nil {
		t.Fatal("expected error when the signature manifest is not an image manifest")
	}
	if !strings.Contains(err.Error(), "get signature layers") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestVerifyImageSignature_InvalidBase64Signature(t *testing.T) {
	_, pubPEM := generateTestKeyPair(t)
	payload := buildPayload(t, testImageDigest)

	host := fakeSignatureRegistry(t, testImageDigest, []signatureLayer{{payload: payload, sigB64: "not-valid-base64!!!"}})
	client := mirrorclient.NewMirrorClient([]string{host}, "")

	err := VerifyImageSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest, pubPEM)
	if err == nil {
		t.Fatal("expected error for a signature annotation that isn't valid base64")
	}
	if !strings.Contains(err.Error(), "decode signature") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestVerifyImageSignature_InvalidJSONPayload(t *testing.T) {
	_, pubPEM := generateTestKeyPair(t)
	sigB64 := base64.StdEncoding.EncodeToString([]byte("irrelevant-bytes"))

	host := fakeSignatureRegistry(t, testImageDigest, []signatureLayer{{payload: []byte("not valid json"), sigB64: sigB64}})
	client := mirrorclient.NewMirrorClient([]string{host}, "")

	err := VerifyImageSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest, pubPEM)
	if err == nil {
		t.Fatal("expected error for a signature payload that isn't valid JSON")
	}
	if !strings.Contains(err.Error(), "parse signature payload") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestVerifyImageSignature_Valid(t *testing.T) {
	priv, pubPEM := generateTestKeyPair(t)
	payload := buildPayload(t, testImageDigest)
	sigB64 := base64.StdEncoding.EncodeToString(signPayload(t, priv, payload))

	host := fakeSignatureRegistry(t, testImageDigest, []signatureLayer{{payload: payload, sigB64: sigB64}})
	client := mirrorclient.NewMirrorClient([]string{host}, "")

	err := VerifyImageSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest, pubPEM)
	if err != nil {
		t.Fatalf("expected valid signature to verify, got: %v", err)
	}
}

func TestVerifyImageSignature_WrongKey(t *testing.T) {
	priv, _ := generateTestKeyPair(t)
	_, wrongPubPEM := generateTestKeyPair(t)
	payload := buildPayload(t, testImageDigest)
	sigB64 := base64.StdEncoding.EncodeToString(signPayload(t, priv, payload))

	host := fakeSignatureRegistry(t, testImageDigest, []signatureLayer{{payload: payload, sigB64: sigB64}})
	client := mirrorclient.NewMirrorClient([]string{host}, "")

	err := VerifyImageSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest, wrongPubPEM)
	if err == nil {
		t.Fatal("expected verification error for signature made with a different key")
	}
}

func TestVerifyImageSignature_TamperedPayloadDigest(t *testing.T) {
	priv, pubPEM := generateTestKeyPair(t)
	// Payload is validly signed, but attests to a *different* image digest
	// than the one we're asking to verify — must be rejected even though
	// the cryptographic signature itself is valid.
	payload := buildPayload(t, testOtherImageDigest)
	sigB64 := base64.StdEncoding.EncodeToString(signPayload(t, priv, payload))

	host := fakeSignatureRegistry(t, testImageDigest, []signatureLayer{{payload: payload, sigB64: sigB64}})
	client := mirrorclient.NewMirrorClient([]string{host}, "")

	err := VerifyImageSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest, pubPEM)
	if err == nil {
		t.Fatal("expected error when signed payload digest does not match requested digest")
	}
}

func TestVerifyImageSignature_TamperedSignatureBytes(t *testing.T) {
	priv, pubPEM := generateTestKeyPair(t)
	payload := buildPayload(t, testImageDigest)
	sig := signPayload(t, priv, payload)
	sig[len(sig)-1] ^= 0xFF // flip a bit
	sigB64 := base64.StdEncoding.EncodeToString(sig)

	host := fakeSignatureRegistry(t, testImageDigest, []signatureLayer{{payload: payload, sigB64: sigB64}})
	client := mirrorclient.NewMirrorClient([]string{host}, "")

	err := VerifyImageSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest, pubPEM)
	if err == nil {
		t.Fatal("expected error for a tampered signature")
	}
}

func TestVerifyImageSignature_MissingAnnotation(t *testing.T) {
	_, pubPEM := generateTestKeyPair(t)
	payload := buildPayload(t, testImageDigest)

	host := fakeSignatureRegistry(t, testImageDigest, []signatureLayer{{payload: payload, noAnnotate: true}})
	client := mirrorclient.NewMirrorClient([]string{host}, "")

	err := VerifyImageSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest, pubPEM)
	if err == nil {
		t.Fatal("expected error when the signature layer has no signature annotation")
	}
}

func TestVerifyImageSignature_NoLayers(t *testing.T) {
	_, pubPEM := generateTestKeyPair(t)

	host := fakeSignatureRegistry(t, testImageDigest, nil)
	client := mirrorclient.NewMirrorClient([]string{host}, "")

	err := VerifyImageSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest, pubPEM)
	if err == nil {
		t.Fatal("expected error when the signature manifest has no layers")
	}
}

func TestVerifyImageSignature_NoSignatureManifest(t *testing.T) {
	_, pubPEM := generateTestKeyPair(t)

	mux := http.NewServeMux()
	mux.HandleFunc(v2PingPath, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == v2PingPath {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")

	client := mirrorclient.NewMirrorClient([]string{host}, "")
	err := VerifyImageSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest, pubPEM)
	if err == nil {
		t.Fatal("expected error when no signature manifest exists")
	}
}

func TestVerifyImageSignature_InvalidPublicKey(t *testing.T) {
	client := mirrorclient.NewMirrorClient(nil, "")
	err := VerifyImageSignature(context.Background(), client, "registry.example.com/example/repo:v1", testImageDigest, []byte("not a pem key"))
	if err == nil {
		t.Fatal("expected error for an invalid public key")
	}
}

func TestVerifyImageSignature_InvalidImageDigest(t *testing.T) {
	_, pubPEM := generateTestKeyPair(t)
	client := mirrorclient.NewMirrorClient(nil, "")
	err := VerifyImageSignature(context.Background(), client, "registry.example.com/example/repo:v1", "not-a-digest", pubPEM)
	if err == nil {
		t.Fatal("expected error for a non-sha256 image digest")
	}
}

func TestVerifyImageSignature_InvalidImageRef(t *testing.T) {
	_, pubPEM := generateTestKeyPair(t)
	client := mirrorclient.NewMirrorClient(nil, "")
	err := VerifyImageSignature(context.Background(), client, ":::invalid", testImageDigest, pubPEM)
	if err == nil {
		t.Fatal("expected error for an invalid image reference")
	}
}

// --- HasValidSignature (existence/shape check, no configured trust key) ---

func TestHasValidSignature_PlainKeyPair_NoCertPresentButShapeValid(t *testing.T) {
	priv, _ := generateTestKeyPair(t)
	payload := buildPayload(t, testImageDigest)
	sigB64 := base64.StdEncoding.EncodeToString(signPayload(t, priv, payload))

	host := fakeSignatureRegistry(t, testImageDigest, []signatureLayer{{payload: payload, sigB64: sigB64}})
	client := mirrorclient.NewMirrorClient([]string{host}, "")

	err := HasValidSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest)
	if err != nil {
		t.Fatalf("expected a well-formed plain-key signature (no embedded cert) to pass the existence check, got: %v", err)
	}
}

func TestHasValidSignature_KeylessWithMatchingCert(t *testing.T) {
	priv, _ := generateTestKeyPair(t)
	certPEM := generateTestCert(t, priv)
	payload := buildPayload(t, testImageDigest)
	sigB64 := base64.StdEncoding.EncodeToString(signPayload(t, priv, payload))

	host := fakeSignatureRegistry(t, testImageDigest, []signatureLayer{
		{payload: payload, sigB64: sigB64, certPEM: string(certPEM)},
	})
	client := mirrorclient.NewMirrorClient([]string{host}, "")

	err := HasValidSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest)
	if err != nil {
		t.Fatalf("expected signature matching its embedded certificate to pass, got: %v", err)
	}
}

func TestHasValidSignature_KeylessWithMismatchedCert(t *testing.T) {
	priv, _ := generateTestKeyPair(t)
	otherPriv, _ := generateTestKeyPair(t)
	// Certificate embeds a DIFFERENT key than the one that produced the
	// signature — self-consistency check must fail.
	certPEM := generateTestCert(t, otherPriv)
	payload := buildPayload(t, testImageDigest)
	sigB64 := base64.StdEncoding.EncodeToString(signPayload(t, priv, payload))

	host := fakeSignatureRegistry(t, testImageDigest, []signatureLayer{
		{payload: payload, sigB64: sigB64, certPEM: string(certPEM)},
	})
	client := mirrorclient.NewMirrorClient([]string{host}, "")

	err := HasValidSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest)
	if err == nil {
		t.Fatal("expected error when the signature does not match its embedded certificate's key")
	}
}

func TestHasValidSignature_TamperedPayloadDigest(t *testing.T) {
	priv, _ := generateTestKeyPair(t)
	payload := buildPayload(t, testOtherImageDigest)
	sigB64 := base64.StdEncoding.EncodeToString(signPayload(t, priv, payload))

	host := fakeSignatureRegistry(t, testImageDigest, []signatureLayer{{payload: payload, sigB64: sigB64}})
	client := mirrorclient.NewMirrorClient([]string{host}, "")

	err := HasValidSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest)
	if err == nil {
		t.Fatal("expected error when signed payload digest does not match requested digest")
	}
}

func TestHasValidSignature_MissingAnnotation(t *testing.T) {
	payload := buildPayload(t, testImageDigest)
	host := fakeSignatureRegistry(t, testImageDigest, []signatureLayer{{payload: payload, noAnnotate: true}})
	client := mirrorclient.NewMirrorClient([]string{host}, "")

	err := HasValidSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest)
	if err == nil {
		t.Fatal("expected error when the signature layer has no signature annotation")
	}
}

func TestHasValidSignature_NoLayers(t *testing.T) {
	host := fakeSignatureRegistry(t, testImageDigest, nil)
	client := mirrorclient.NewMirrorClient([]string{host}, "")

	err := HasValidSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest)
	if err == nil {
		t.Fatal("expected error when the signature manifest has no layers")
	}
}

func TestHasValidSignature_NoSignatureManifest(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc(v2PingPath, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == v2PingPath {
			w.WriteHeader(http.StatusOK)
			return
		}
		http.NotFound(w, r)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")

	client := mirrorclient.NewMirrorClient([]string{host}, "")
	err := HasValidSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest)
	if err == nil {
		t.Fatal("expected error when no signature manifest exists")
	}
}

func TestHasValidSignature_InvalidImageDigest(t *testing.T) {
	client := mirrorclient.NewMirrorClient(nil, "")
	err := HasValidSignature(context.Background(), client, "registry.example.com/example/repo:v1", "not-a-digest")
	if err == nil {
		t.Fatal("expected error for a non-sha256 image digest")
	}
}

func TestHasValidSignature_GetLayersError(t *testing.T) {
	host := fakeManifestListSignatureRegistry(t, testImageDigest)
	client := mirrorclient.NewMirrorClient([]string{host}, "")

	err := HasValidSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest)
	if err == nil {
		t.Fatal("expected error when the signature manifest is not an image manifest")
	}
	if !strings.Contains(err.Error(), "get signature layers") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestHasValidSignature_InvalidBase64Signature(t *testing.T) {
	payload := buildPayload(t, testImageDigest)
	host := fakeSignatureRegistry(t, testImageDigest, []signatureLayer{{payload: payload, sigB64: "not-valid-base64!!!"}})
	client := mirrorclient.NewMirrorClient([]string{host}, "")

	err := HasValidSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest)
	if err == nil {
		t.Fatal("expected error for a signature annotation that isn't valid base64")
	}
}

func TestHasValidSignature_InvalidJSONPayload(t *testing.T) {
	sigB64 := base64.StdEncoding.EncodeToString([]byte("irrelevant-bytes"))
	host := fakeSignatureRegistry(t, testImageDigest, []signatureLayer{{payload: []byte("not valid json"), sigB64: sigB64}})
	client := mirrorclient.NewMirrorClient([]string{host}, "")

	err := HasValidSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest)
	if err == nil {
		t.Fatal("expected error for a signature payload that isn't valid JSON")
	}
}

func TestHasValidSignature_InvalidEmbeddedCertPEM(t *testing.T) {
	priv, _ := generateTestKeyPair(t)
	payload := buildPayload(t, testImageDigest)
	sigB64 := base64.StdEncoding.EncodeToString(signPayload(t, priv, payload))

	host := fakeSignatureRegistry(t, testImageDigest, []signatureLayer{
		{payload: payload, sigB64: sigB64, certPEM: "not a valid pem certificate"},
	})
	client := mirrorclient.NewMirrorClient([]string{host}, "")

	err := HasValidSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest)
	if err == nil {
		t.Fatal("expected error for a malformed embedded certificate")
	}
	if !strings.Contains(err.Error(), "parse embedded certificate") {
		t.Errorf("unexpected error message: %v", err)
	}
}

func TestVerifyImageSignature_LegacyKeyAlgorithms(t *testing.T) {
	t.Parallel()
	payload := buildPayload(t, testImageDigest)

	ecdsaCurves := []struct {
		name  string
		curve elliptic.Curve
	}{
		{name: "ECDSA P-384 with SHA-256", curve: elliptic.P384()},
		{name: "ECDSA P-521 with SHA-256", curve: elliptic.P521()},
	}

	for _, tc := range ecdsaCurves {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			priv, err := ecdsa.GenerateKey(tc.curve, rand.Reader)
			if err != nil {
				t.Fatalf("generate key: %v", err)
			}
			pubPEM, err := cryptoutils.MarshalPublicKeyToPEM(&priv.PublicKey)
			if err != nil {
				t.Fatalf("marshal public key: %v", err)
			}
			certPEM := generateTestCert(t, priv)
			// Legacy cosign v2 signs .sig layers with SHA-256 even for P-384/P-521 keys.
			sigB64 := base64.StdEncoding.EncodeToString(signPayload(t, priv, payload))

			host := fakeSignatureRegistry(t, testImageDigest, []signatureLayer{
				{payload: payload, sigB64: sigB64, certPEM: string(certPEM)},
			})
			client := mirrorclient.NewMirrorClient([]string{host}, "")

			if err := VerifyImageSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest, pubPEM); err != nil {
				t.Fatalf("VerifyImageSignature failed for legacy %s: %v", tc.name, err)
			}
			if err := HasValidSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest); err != nil {
				t.Fatalf("HasValidSignature failed for legacy %s: %v", tc.name, err)
			}
		})
	}

	t.Run("Ed25519", func(t *testing.T) {
		t.Parallel()
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("generate Ed25519 key: %v", err)
		}
		pubPEM, err := cryptoutils.MarshalPublicKeyToPEM(pub)
		if err != nil {
			t.Fatalf("marshal Ed25519 public key: %v", err)
		}
		signer, err := signature.LoadED25519Signer(priv)
		if err != nil {
			t.Fatalf("load Ed25519 signer: %v", err)
		}
		sig, err := signer.SignMessage(bytes.NewReader(payload))
		if err != nil {
			t.Fatalf("sign payload: %v", err)
		}
		sigB64 := base64.StdEncoding.EncodeToString(sig)

		host := fakeSignatureRegistry(t, testImageDigest, []signatureLayer{{payload: payload, sigB64: sigB64}})
		client := mirrorclient.NewMirrorClient([]string{host}, "")

		if err := VerifyImageSignature(context.Background(), client, host+"/example/repo:v1", testImageDigest, pubPEM); err != nil {
			t.Fatalf("VerifyImageSignature failed for legacy Ed25519: %v", err)
		}
	})
}
