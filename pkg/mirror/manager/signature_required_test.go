package manager

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/imagestate"
)

const signedIS = "signed"

func TestNeedsSignatureCheck(t *testing.T) {
	required := map[string]bool{signedIS: true, "other": false}
	digestRef := "reg.example.com/a@sha256:" + strings.Repeat("a", 64)
	const tagRef = "reg.example.com/a:v1"
	for _, tc := range []struct {
		name  string
		dest  string
		entry imagestate.ImageEntry
		owner string
		want  bool
	}{
		{"digest", digestRef, imagestate.ImageEntry{Origin: imagestate.OriginOperator}, signedIS, true},
		{"not required", digestRef, imagestate.ImageEntry{Origin: imagestate.OriginOperator}, "other", false},
		{"already verified", digestRef, imagestate.ImageEntry{SignatureVerified: true}, signedIS, false},
		{"additional by tag", tagRef, imagestate.ImageEntry{Origin: imagestate.OriginAdditional}, signedIS, true},
		{"helm image by tag", tagRef, imagestate.ImageEntry{Origin: imagestate.OriginHelm}, signedIS, true},
		{"helm chart", tagRef, imagestate.ImageEntry{Origin: imagestate.OriginHelmChart}, signedIS, false},
		{"release by tag", tagRef, imagestate.ImageEntry{Origin: imagestate.OriginRelease}, signedIS, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := needsSignatureCheck(tc.dest, &tc.entry, []string{tc.owner}, required); got != tc.want {
				t.Errorf("needsSignatureCheck() = %v, want %v", got, tc.want)
			}
		})
	}
}

// unsignedRegistry serves every manifest except signatures.
func unsignedRegistry(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == registryPingPath {
			return
		}
		if strings.HasSuffix(r.URL.Path, ".sig") || !strings.Contains(r.URL.Path, "/manifests/") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
		w.Header().Set("Docker-Content-Digest", "sha256:"+strings.Repeat("b", 64))
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://")
}

func signatureManager(t *testing.T, host, dest string, entry *imagestate.ImageEntry) *MirrorManager {
	t.Helper()
	m := newTestManagerForSignatureCheck(t, host)
	m.imageState = imagestate.ImageState{dest: entry}
	m.owners = map[string][]string{dest: {signedIS}}
	m.mirrored = map[string]bool{dest: true}
	m.requireSignedByIS = map[string]bool{signedIS: true}
	return m
}

// TestSignatureChecks_TagOnlyDestination covers the check that runs right
// after a copy, for an image mirrored under a plain tag.
func TestSignatureChecks_TagOnlyDestination(t *testing.T) {
	for _, tc := range []struct {
		name      string
		host      func(t *testing.T) string
		wantState string
	}{
		{"signed", func(t *testing.T) string {
			return fakeCosignSignatureServer(t, "sha256:"+strings.Repeat("a", 64))
		}, stateMirrored},
		{"unsigned", unsignedRegistry, stateFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := tc.host(t)
			dest := host + "/example/repo:v1"
			entry := &imagestate.ImageEntry{Source: "src@sha256:" + strings.Repeat("a", 64), State: stateMirrored, Origin: imagestate.OriginAdditional}
			m := signatureManager(t, host, dest, entry)

			m.mu.Lock()
			if n := m.unverifiedLocked(m.imageState); n != 1 {
				t.Errorf("unverified before the check = %d, want 1", n)
			}
			m.startSignatureChecksLocked(context.Background())
			m.mu.Unlock()

			deadline := time.Now().Add(20 * time.Second)
			for {
				m.mu.Lock()
				running := m.driftSweepRunning
				m.mu.Unlock()
				if !running {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("signature check did not finish")
				}
				time.Sleep(10 * time.Millisecond)
			}

			m.mu.Lock()
			defer m.mu.Unlock()
			if entry.State != tc.wantState || entry.SignatureVerified != (tc.wantState == stateMirrored) {
				t.Errorf("entry = %+v, want state %s", entry, tc.wantState)
			}
			if n := m.unverifiedLocked(m.imageState); n != 0 {
				t.Errorf("unverified after the check = %d, want 0", n)
			}
			// Nothing is left to check: no further sweep is started.
			m.startSignatureChecksLocked(context.Background())
			if m.driftSweepRunning {
				t.Error("started a sweep although nothing needs checking")
			}
		})
	}
}

// TestDriftCheck_PermanentlyFailedUnsigned verifies that an unsigned image is
// not declared Mirrored again merely because it exists in the registry.
func TestDriftCheck_PermanentlyFailedUnsigned(t *testing.T) {
	for _, tc := range []struct {
		name      string
		host      func(t *testing.T) string
		wantState string
	}{
		{"unsigned", unsignedRegistry, stateFailed},
		{"signed", func(t *testing.T) string {
			return fakeCosignSignatureServer(t, "sha256:"+strings.Repeat("a", 64))
		}, stateMirrored},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := tc.host(t)
			dest := host + "/example/repo:sha256-" + strings.Repeat("a", 64)
			entry := &imagestate.ImageEntry{Source: "src", State: stateFailed, PermanentlyFailed: true, Origin: imagestate.OriginOperator}
			m := signatureManager(t, host, dest, entry)
			m.mirrored = map[string]bool{}

			m.checkDriftOne(context.Background(), dest, m.requireSignedByIS)

			if entry.State != tc.wantState {
				t.Errorf("state = %s, want %s", entry.State, tc.wantState)
			}
		})
	}
}

func TestApplyStatus_NewCopyNeedsNewSignatureCheck(t *testing.T) {
	const dest = "reg.example.com/example/repo:v1"
	entry := &imagestate.ImageEntry{Source: "src", State: statePending, SignatureVerified: true, Origin: imagestate.OriginAdditional}
	m := signatureManager(t, "reg.example.com", dest, entry)
	m.applyStatusLocked(WorkerStatusRequest{Source: "src", Destination: dest})
	if entry.State != stateMirrored || entry.SignatureVerified {
		t.Errorf("entry = %+v, want Mirrored and unverified", entry)
	}
}
