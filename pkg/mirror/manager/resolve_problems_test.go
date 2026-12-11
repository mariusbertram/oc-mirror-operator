package manager

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/imagestate"
)

// TestCatalogProblemInStatus verifies that the status says which catalog could
// not be used and why, and stops saying so once it could.
func TestCatalogProblemInStatus(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == registryPingPath:
		case strings.Contains(r.URL.Path, "/signed-index/"):
			w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
			w.Header().Set("Docker-Content-Digest", digest)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")

	is := &mirrorv1alpha1.ImageSet{
		ObjectMeta: metav1.ObjectMeta{Name: "ops", Namespace: "default", Generation: 1},
		Spec: mirrorv1alpha1.ImageSetSpec{Mirror: mirrorv1alpha1.Mirror{Operators: []mirrorv1alpha1.Operator{
			{Catalog: host + "/missing-index:v1"},
			{Catalog: host + "/signed-index:v1", SignatureVerification: &mirrorv1alpha1.CosignVerification{
				PublicKeySecretRef: corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "no-such-secret"}, Key: "cosign.pub"}}},
		}}},
	}
	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "mt", Namespace: "default"},
		Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: host + "/mirror", Insecure: true, ImageSets: []string{"ops"}},
	}
	m, c := newCrossMajorTestManager(t, is, mt)
	m.setTargetInsecureHosts([]string{host})

	res, err := m.resolveImageSetWithResult(context.Background(), is.DeepCopy(), mt, imagestate.ImageState{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.hadError || len(res.problems) != 2 {
		t.Fatalf("hadError = %v, problems = %q, want two problems", res.hadError, res.problems)
	}

	ready := func(state imagestate.ImageState, problems []string) *metav1.Condition {
		t.Helper()
		m.mu.Lock()
		m.setResolveProblemsLocked(is.Name, problems)
		ok := m.updateImageSetStatusLocked(context.Background(), mt, is.DeepCopy(), state, false)
		m.mu.Unlock()
		if !ok {
			t.Fatal("status was not updated")
		}
		got := &mirrorv1alpha1.ImageSet{}
		if err := c.Get(context.Background(), client.ObjectKeyFromObject(is), got); err != nil {
			t.Fatal(err)
		}
		return apimeta.FindStatusCondition(got.Status.TargetStatus(mt.Name).Conditions, conditionReady)
	}
	one := imagestate.ImageState{"d": {Source: "s", State: stateMirrored}}

	cond := ready(imagestate.ImageState{}, res.problems)
	if cond.Reason != mirrorv1alpha1.ReasonEmpty || !strings.Contains(cond.Message, "missing-index:v1: cannot be reached") ||
		!strings.Contains(cond.Message, "signed-index:v1: signature verification failed: get public key secret no-such-secret") {
		t.Errorf("without images: Ready = %+v", cond)
	}
	if cond = ready(one, res.problems); cond.Status != metav1.ConditionTrue || cond.Reason != reasonCollectedWithWarnings || !strings.Contains(cond.Message, "missing-index") {
		t.Errorf("with images: Ready = %+v", cond)
	}
	if cond = ready(one, nil); cond.Reason == reasonCollectedWithWarnings || strings.Contains(cond.Message, "missing-index") {
		t.Errorf("after recovery: Ready = %+v", cond)
	}
}

func TestCatalogProblemIsShortAndOnOneLine(t *testing.T) {
	got := catalogProblem("reg.example.com/index:v1", "cannot be reached", errors.New("line one\nline two "+strings.Repeat("ü", 1000)))
	if strings.Contains(got, "\n") || !strings.Contains(got, "line one line two") || len([]rune(got)) != 501 {
		t.Errorf("catalogProblem() = %q (%d runes)", got, len([]rune(got)))
	}
}

func TestDropRemovedImageSetsForgetsResolveProblems(t *testing.T) {
	m := &MirrorManager{resolveProblems: map[string][]string{"kept": {"x"}, "removed": {"y"}}}
	m.dropRemovedImageSetsLocked(&mirrorv1alpha1.MirrorTarget{Spec: mirrorv1alpha1.MirrorTargetSpec{ImageSets: []string{"kept"}}})
	if len(m.resolveProblems) != 1 || m.resolveProblems["kept"] == nil {
		t.Errorf("resolveProblems = %v", m.resolveProblems)
	}
}

// TestReleaseProblemInStatus verifies that a channel without a matching
// release is named, without making the manager retry on every tick.
func TestReleaseProblemInStatus(t *testing.T) {
	serveReleaseGraph(t)
	ch := mirrorv1alpha1.ReleaseChannel{Name: "stable-4.18", MinVersion: "4.18.9", MaxVersion: "4.18.1", SkipSignatureVerification: true}
	is := &mirrorv1alpha1.ImageSet{
		ObjectMeta: metav1.ObjectMeta{Name: "rel", Namespace: "default"},
		Spec:       mirrorv1alpha1.ImageSetSpec{Mirror: mirrorv1alpha1.Mirror{Platform: mirrorv1alpha1.Platform{Channels: []mirrorv1alpha1.ReleaseChannel{ch}}}},
	}
	mt := &mirrorv1alpha1.MirrorTarget{Spec: mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.example.com/m"}}
	m, _ := newCrossMajorTestManager(t)
	res, err := m.resolveImageSetWithResult(context.Background(), is, mt, imagestate.ImageState{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.problems) != 1 || !strings.HasPrefix(res.problems[0], "release channel stable-4.18: ") {
		t.Errorf("problems = %q", res.problems)
	}
}

func TestMissingPackageNotices(t *testing.T) {
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "oc-mirror-mt-index-upstream-packages", Namespace: "default"},
		Data:       map[string]string{"packages.json": `{"packages":[{"name":"known"}]}`},
	}
	m, _ := newCrossMajorTestManager(t, cm)
	op := mirrorv1alpha1.Operator{Catalog: "reg/index:v1", Packages: []mirrorv1alpha1.IncludePackage{{Name: "known"}, {Name: "typo"}}}

	got := m.missingPackageNotices(context.Background(), op, "index")
	if len(got) != 1 || got[0] != "catalog reg/index:v1: no such package: typo" {
		t.Errorf("notices = %q", got)
	}
	if got := m.missingPackageNotices(context.Background(), op, "unsaved"); got != nil {
		t.Errorf("without a package list: notices = %q", got)
	}
	op.Packages = op.Packages[:1]
	if got := m.missingPackageNotices(context.Background(), op, "index"); got != nil {
		t.Errorf("nothing missing: notices = %q", got)
	}
}
