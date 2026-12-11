package manager

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/regclient/regclient"
	"github.com/regclient/regclient/types/descriptor"
	"github.com/regclient/regclient/types/manifest"
	"github.com/regclient/regclient/types/mediatype"
	v1 "github.com/regclient/regclient/types/oci/v1"
	"github.com/regclient/regclient/types/ref"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror"
	mirrorclient "github.com/mariusbertram/oc-mirror-operator/pkg/mirror/client"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/export"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/imagestate"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/release"
)

const (
	testChannel422 = "stable-4.22"
	testChannel50  = "stable-5.0"
)

func buildCrossMajorReleasePayload(t *testing.T, compImage string) string {
	t.Helper()
	var buf bytes.Buffer
	gzw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gzw)
	ir := []byte(`{"spec":{"tags":[{"name":"etcd","from":{"name":"` + compImage + `"}}]}}`)
	if err := tw.WriteHeader(&tar.Header{
		Typeflag: tar.TypeReg,
		Name:     "release-manifests/image-references",
		Size:     int64(len(ir)),
		Mode:     0o644,
	}); err != nil {
		t.Fatalf("write tar header: %v", err)
	}
	if _, err := tw.Write(ir); err != nil {
		t.Fatalf("write tar body: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}

	layer := buf.Bytes()
	dir := t.TempDir()
	ctx := context.Background()
	rc := regclient.New()
	t.Cleanup(func() { _ = rc.Close(ctx, ref.Ref{}) })

	r, err := ref.New("ocidir://" + dir + ":payload")
	if err != nil {
		t.Fatalf("ref.New: %v", err)
	}
	cfg := []byte(`{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":[]}}`)
	cfgDesc := descriptor.Descriptor{
		MediaType: mediatype.OCI1ImageConfig,
		Digest:    digest.FromBytes(cfg),
		Size:      int64(len(cfg)),
	}
	if _, err := rc.BlobPut(ctx, r, cfgDesc, bytes.NewReader(cfg)); err != nil {
		t.Fatalf("BlobPut config: %v", err)
	}
	layerDesc := descriptor.Descriptor{
		MediaType: mediatype.OCI1LayerGzip,
		Digest:    digest.FromBytes(layer),
		Size:      int64(len(layer)),
	}
	if _, err := rc.BlobPut(ctx, r, layerDesc, bytes.NewReader(layer)); err != nil {
		t.Fatalf("BlobPut layer: %v", err)
	}
	m, err := manifest.New(manifest.WithOrig(v1.Manifest{
		Versioned: v1.ManifestSchemaVersion,
		MediaType: mediatype.OCI1Manifest,
		Config:    cfgDesc,
		Layers:    []descriptor.Descriptor{layerDesc},
	}))
	if err != nil {
		t.Fatalf("manifest.New: %v", err)
	}
	if err := rc.ManifestPut(ctx, r, m); err != nil {
		t.Fatalf("ManifestPut: %v", err)
	}
	return "ocidir://" + dir + ":payload"
}

func newCrossMajorTestManager(t *testing.T, objs ...client.Object) (*MirrorManager, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = mirrorv1alpha1.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&mirrorv1alpha1.ImageSet{}).
		WithObjects(objs...).
		Build()
	m := NewWithClients(c, k8sfake.NewClientset(), "mt", "default", "worker:latest", "", scheme)
	return m, c
}

func TestCrossMajorBridge_LiveAndExportConsistentWithComponents(t *testing.T) {
	p4220 := buildCrossMajorReleasePayload(t, "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:4220")
	p4225 := buildCrossMajorReleasePayload(t, "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:4225")
	p4227 := buildCrossMajorReleasePayload(t, "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:4227")
	p500 := buildCrossMajorReleasePayload(t, "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:5000")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("channel") {
		case testChannel422:
			_ = json.NewEncoder(w).Encode(release.Graph{
				Nodes: []release.Node{
					{Version: "4.22.0", Image: p4220},
					{Version: "4.22.5", Image: p4225},
					{Version: "4.22.7", Image: p4227},
				},
				Edges: [][]int{{0, 1}, {1, 2}},
			})
		case testChannel50:
			_ = json.NewEncoder(w).Encode(release.Graph{
				Nodes: []release.Node{
					{Version: "4.22.7", Image: p4227},
					{Version: "5.0.0", Image: p500},
				},
				Edges: [][]int{{0, 1}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	origURL := release.OcpUpdateURL
	release.OcpUpdateURL = srv.URL
	defer func() { release.OcpUpdateURL = origURL }()

	is := &mirrorv1alpha1.ImageSet{
		ObjectMeta: metav1.ObjectMeta{Name: "upgrade-is", Namespace: "default", Generation: 1},
		Spec: mirrorv1alpha1.ImageSetSpec{
			Mirror: mirrorv1alpha1.Mirror{
				Platform: mirrorv1alpha1.Platform{
					Architectures: []string{"amd64"},
					Channels: []mirrorv1alpha1.ReleaseChannel{
						{Name: "stable-4.22", MinVersion: "4.22.0", MaxVersion: "4.22.5", SkipSignatureVerification: true},
						{Name: "stable-5.0", MaxVersion: "5.0.0", SkipSignatureVerification: true},
					},
				},
			},
		},
	}
	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "mt", Namespace: "default"},
		Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.io", ImageSets: []string{"upgrade-is"}},
	}

	m, _ := newCrossMajorTestManager(t, is, mt)
	liveRes, err := m.resolveImageSetWithResult(context.Background(), is.DeepCopy(), mt, imagestate.ImageState{})
	if err != nil {
		t.Fatalf("resolveImageSetWithResult() error = %v", err)
	}
	if liveRes.hadError {
		t.Fatalf("expected hadError = false")
	}
	if !liveRes.hasCrossMajor || len(liveRes.warnings) != 0 {
		t.Fatalf("expected clean cross-major resolve, got hasCrossMajor=%v warnings=%v", liveRes.hasCrossMajor, liveRes.warnings)
	}

	col := mirror.NewCollector(mirrorclient.NewMirrorClient(nil, ""))
	exported, err := export.BuildManifest(context.Background(), col, &is.Spec, mt.Spec.Registry)
	if err != nil {
		t.Fatalf("BuildManifest() error = %v", err)
	}
	if len(exported.Warnings) != 0 {
		t.Fatalf("unexpected export warnings: %v", exported.Warnings)
	}

	liveDests := make([]string, 0, len(liveRes.state))
	exportDests := make([]string, 0, len(exported.Images))
	for dest := range liveRes.state {
		liveDests = append(liveDests, dest)
	}
	for _, entry := range exported.Images {
		exportDests = append(exportDests, entry.Destination)
	}
	sort.Strings(liveDests)
	sort.Strings(exportDests)

	if !slices.Equal(liveDests, exportDests) {
		t.Fatalf("live and export plans diverged:\nlive:   %v\nexport: %v", liveDests, exportDests)
	}

	// Verify the missing intermediate patch 4.22.7 and its component image are present once.
	wantBridgePayload := "reg.io/openshift/release-images:4.22.7-x86_64"
	wantBridgeComp := "reg.io/openshift/release:4.22.7-x86_64-etcd"
	if _, ok := liveRes.state[wantBridgePayload]; !ok {
		t.Errorf("missing bridge payload %s in live state", wantBridgePayload)
	}
	if _, ok := liveRes.state[wantBridgeComp]; !ok {
		t.Errorf("missing bridge component %s in live state", wantBridgeComp)
	}
}

func TestCrossMajorBridge_ArchitectureSpecificPaths(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("channel") + ":" + r.URL.Query().Get("arch") {
		case "stable-4.22:amd64":
			_ = json.NewEncoder(w).Encode(release.Graph{
				Nodes: []release.Node{
					{Version: "4.22.0", Image: "quay.io/ocp/release@sha256:amd4220"},
					{Version: "4.22.7", Image: "quay.io/ocp/release@sha256:amd4227"},
				},
				Edges: [][]int{{0, 1}},
			})
		case "stable-5.0:amd64":
			_ = json.NewEncoder(w).Encode(release.Graph{
				Nodes: []release.Node{
					{Version: "4.22.7", Image: "quay.io/ocp/release@sha256:amd4227"},
					{Version: "5.0.0", Image: "quay.io/ocp/release@sha256:amd5000"},
				},
				Edges: [][]int{{0, 1}},
			})
		case "stable-4.22:arm64":
			_ = json.NewEncoder(w).Encode(release.Graph{
				Nodes: []release.Node{
					{Version: "4.22.0", Image: "quay.io/ocp/release@sha256:arm4220"},
					{Version: "4.22.8", Image: "quay.io/ocp/release@sha256:arm4228"},
				},
				Edges: [][]int{{0, 1}},
			})
		case "stable-5.0:arm64":
			_ = json.NewEncoder(w).Encode(release.Graph{
				Nodes: []release.Node{
					{Version: "4.22.8", Image: "quay.io/ocp/release@sha256:arm4228"},
					{Version: "5.0.0", Image: "quay.io/ocp/release@sha256:arm5000"},
				},
				Edges: [][]int{{0, 1}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	origURL := release.OcpUpdateURL
	release.OcpUpdateURL = srv.URL
	defer func() { release.OcpUpdateURL = origURL }()

	is := &mirrorv1alpha1.ImageSet{
		ObjectMeta: metav1.ObjectMeta{Name: "multi-arch-upgrade", Namespace: "default"},
		Spec: mirrorv1alpha1.ImageSetSpec{
			Mirror: mirrorv1alpha1.Mirror{
				Platform: mirrorv1alpha1.Platform{
					Architectures: []string{"amd64", "arm64"},
					Channels: []mirrorv1alpha1.ReleaseChannel{
						{Name: "stable-4.22", MaxVersion: "4.22.0", SkipSignatureVerification: true},
						{Name: "stable-5.0", MaxVersion: "5.0.0", SkipSignatureVerification: true},
					},
				},
			},
		},
	}
	mt := &mirrorv1alpha1.MirrorTarget{Spec: mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.io"}}
	m, _ := newCrossMajorTestManager(t, is, mt)

	res, err := m.resolveImageSetWithResult(context.Background(), is.DeepCopy(), mt, imagestate.ImageState{})
	if err != nil {
		t.Fatalf("resolveImageSetWithResult() error = %v", err)
	}
	if len(res.warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", res.warnings)
	}
	if _, ok := res.state["reg.io/openshift/release-images:4.22.7-x86_64"]; !ok {
		t.Error("expected amd64 bridge 4.22.7-x86_64")
	}
	if _, ok := res.state["reg.io/openshift/release-images:4.22.8-aarch64"]; !ok {
		t.Error("expected arm64 bridge 4.22.8-aarch64")
	}
	if _, ok := res.state["reg.io/openshift/release-images:4.22.8-x86_64"]; ok {
		t.Error("amd64 must not receive arm64-only bridge 4.22.8")
	}
	if _, ok := res.state["reg.io/openshift/release-images:4.22.7-aarch64"]; ok {
		t.Error("arm64 must not receive amd64-only bridge 4.22.7")
	}
}

func TestCrossMajorBridge_HonorsSignatureVerification(t *testing.T) {
	// One channel requires signature verification and the other skips it:
	// bridge releases MUST still be verified.
	ch422 := mirrorv1alpha1.ReleaseChannel{Name: "stable-4.22", MaxVersion: "4.22.0", SkipSignatureVerification: false}
	ch50 := mirrorv1alpha1.ReleaseChannel{Name: "stable-5.0", MaxVersion: "5.0.0", SkipSignatureVerification: true}
	is := &mirrorv1alpha1.ImageSet{
		ObjectMeta: metav1.ObjectMeta{Name: "sig-is", Namespace: "default"},
		Spec: mirrorv1alpha1.ImageSetSpec{
			Mirror: mirrorv1alpha1.Mirror{
				Platform: mirrorv1alpha1.Platform{
					Architectures: []string{"amd64"},
					Channels:      []mirrorv1alpha1.ReleaseChannel{ch422, ch50},
				},
			},
		},
	}
	mt := &mirrorv1alpha1.MirrorTarget{Spec: mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.io"}}
	m, _ := newCrossMajorTestManager(t, is, mt)

	g422 := &release.Graph{
		Nodes: []release.Node{
			{Version: "4.22.0", Image: "quay.io/ocp/release@sha256:4220"},
			// Unsigned / digest-less bridge payload: verifyReleaseNodes must reject it.
			{Version: "4.22.7", Image: "quay.io/ocp/release:4.22.7-unsigned"},
		},
		Edges: [][]int{{0, 1}},
	}
	g50 := &release.Graph{
		Nodes: []release.Node{
			{Version: "4.22.7", Image: "quay.io/ocp/release:4.22.7-unsigned"},
			{Version: "5.0.0", Image: "quay.io/ocp/release@sha256:5000"},
		},
		Edges: [][]int{{0, 1}},
	}

	col, _ := m.buildCollector(mt)
	newState := imagestate.ImageState{}
	annotations := map[string]string{}
	var res releaseResolveResult
	if err := m.resolveCrossMajorBridge(
		context.Background(),
		col,
		is,
		mt,
		[]string{"amd64"},
		map[string][]release.ChannelResolution{
			"amd64": {
				{Channel: mirror.ReleaseChannelSpec(ch422), Nodes: g422.Nodes[:1], Graph: g422},
				{Channel: mirror.ReleaseChannelSpec(ch50), Nodes: g50.Nodes[1:], Graph: g50},
			},
		},
		map[string]mirrorv1alpha1.ReleaseChannel{
			"stable-4.22": ch422,
			"stable-5.0":  ch50,
		},
		false,
		imagestate.ImageState{},
		newState,
		annotations,
		false,
		nil,
		&res,
	); err != nil {
		t.Fatalf("resolveCrossMajorBridge unexpected error: %v", err)
	}

	if !res.hadError {
		t.Fatal("expected hadError=true when required bridge release fails signature verification")
	}
	if _, exists := newState["reg.io/openshift/release-images:4.22.7-x86_64"]; exists {
		t.Fatal("unsigned bridge release must NOT be added to imagestate")
	}
	if len(res.warnings) == 0 || !strings.Contains(res.warnings[0], "signature verification") {
		t.Fatalf("expected signature verification warning, got %v", res.warnings)
	}
	bridgeSig := mirrorv1alpha1.ReleaseBridgeSignature(is.Spec.Mirror.Platform.Channels, []string{"amd64"}, false)
	if _, cached := annotations[mirrorv1alpha1.ReleaseDigestAnnotationKey(bridgeSig)]; cached {
		t.Fatal("rejected bridge must not write a cache annotation")
	}
}

func TestCrossMajorBridge_CacheInvalidationWhenPathChanges(t *testing.T) {
	var mu sync.Mutex
	phase := 1 // 1: bridge 4.22.7, 2: bridge 4.22.9, 3: direct edge 4.22.5 -> 5.0.0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		p := phase
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("channel") {
		case testChannel422:
			switch p {
			case 1:
				_ = json.NewEncoder(w).Encode(release.Graph{
					Nodes: []release.Node{
						{Version: "4.22.0", Image: "quay.io/ocp/release@sha256:4220"},
						{Version: "4.22.5", Image: "quay.io/ocp/release@sha256:4225"},
						{Version: "4.22.7", Image: "quay.io/ocp/release@sha256:4227"},
					},
					Edges: [][]int{{0, 1}, {1, 2}},
				})
			case 2:
				_ = json.NewEncoder(w).Encode(release.Graph{
					Nodes: []release.Node{
						{Version: "4.22.0", Image: "quay.io/ocp/release@sha256:4220"},
						{Version: "4.22.5", Image: "quay.io/ocp/release@sha256:4225"},
						{Version: "4.22.9", Image: "quay.io/ocp/release@sha256:4229"},
					},
					Edges: [][]int{{0, 1}, {1, 2}},
				})
			case 3:
				_ = json.NewEncoder(w).Encode(release.Graph{
					Nodes: []release.Node{
						{Version: "4.22.0", Image: "quay.io/ocp/release@sha256:4220"},
						{Version: "4.22.5", Image: "quay.io/ocp/release@sha256:4225"},
					},
					Edges: [][]int{{0, 1}},
				})
			}
		case testChannel50:
			switch p {
			case 1:
				_ = json.NewEncoder(w).Encode(release.Graph{
					Nodes: []release.Node{
						{Version: "4.22.7", Image: "quay.io/ocp/release@sha256:4227"},
						{Version: "5.0.0", Image: "quay.io/ocp/release@sha256:5000"},
					},
					Edges: [][]int{{0, 1}},
				})
			case 2:
				_ = json.NewEncoder(w).Encode(release.Graph{
					Nodes: []release.Node{
						{Version: "4.22.9", Image: "quay.io/ocp/release@sha256:4229"},
						{Version: "5.0.0", Image: "quay.io/ocp/release@sha256:5000"},
					},
					Edges: [][]int{{0, 1}},
				})
			case 3:
				_ = json.NewEncoder(w).Encode(release.Graph{
					Nodes: []release.Node{
						{Version: "4.22.5", Image: "quay.io/ocp/release@sha256:4225"},
						{Version: "5.0.0", Image: "quay.io/ocp/release@sha256:5000"},
					},
					Edges: [][]int{{0, 1}},
				})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	origURL := release.OcpUpdateURL
	release.OcpUpdateURL = srv.URL
	defer func() { release.OcpUpdateURL = origURL }()

	is := &mirrorv1alpha1.ImageSet{
		ObjectMeta: metav1.ObjectMeta{Name: "cache-is", Namespace: "default"},
		Spec: mirrorv1alpha1.ImageSetSpec{
			Mirror: mirrorv1alpha1.Mirror{
				Platform: mirrorv1alpha1.Platform{
					Architectures: []string{"amd64"},
					Channels: []mirrorv1alpha1.ReleaseChannel{
						{Name: "stable-4.22", MinVersion: "4.22.0", MaxVersion: "4.22.5", SkipSignatureVerification: true},
						{Name: "stable-5.0", MaxVersion: "5.0.0", SkipSignatureVerification: true},
					},
				},
			},
		},
	}
	mt := &mirrorv1alpha1.MirrorTarget{Spec: mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.io"}}
	m, _ := newCrossMajorTestManager(t, is, mt)

	bridgeKey := mirrorv1alpha1.ReleaseDigestAnnotationKey(
		mirrorv1alpha1.ReleaseBridgeSignature(is.Spec.Mirror.Platform.Channels, []string{"amd64"}, false),
	)

	// Round 1: initial resolve caches bridge 4.22.7.
	is1 := is.DeepCopy()
	res1, err := m.resolveImageSetWithResult(context.Background(), is1, mt, imagestate.ImageState{})
	if err != nil {
		t.Fatalf("round 1 error = %v", err)
	}
	if _, ok := res1.state["reg.io/openshift/release-images:4.22.7-x86_64"]; !ok {
		t.Fatalf("round 1 missing bridge 4.22.7: %v", res1.state)
	}
	sig1 := is1.Annotations[bridgeKey]
	if sig1 == "" {
		t.Fatal("round 1 expected bridge cache annotation to be set")
	}

	// Mark entries Mirrored and re-run with identical graphs -> cache hit preserves state.
	for _, e := range res1.state {
		e.State = stateMirrored
	}
	is1Hit := is1.DeepCopy()
	resHit, err := m.resolveImageSetWithResult(context.Background(), is1Hit, mt, res1.state)
	if err != nil {
		t.Fatalf("cache-hit round error = %v", err)
	}
	if resHit.stateChanged {
		t.Error("expected cache hit to leave state unchanged")
	}
	if is1Hit.Annotations[bridgeKey] != sig1 {
		t.Errorf("bridge cache annotation changed on cache hit: %s != %s", is1Hit.Annotations[bridgeKey], sig1)
	}

	// Round 2: Cincinnati switches bridge from 4.22.7 -> 4.22.9 while channel selections stay identical.
	mu.Lock()
	phase = 2
	mu.Unlock()
	is2 := is1Hit.DeepCopy()
	res2, err := m.resolveImageSetWithResult(context.Background(), is2, mt, resHit.state)
	if err != nil {
		t.Fatalf("round 2 error = %v", err)
	}
	if !res2.stateChanged {
		t.Fatal("expected stateChanged=true when required bridge path changed")
	}
	if _, ok := res2.state["reg.io/openshift/release-images:4.22.9-x86_64"]; !ok {
		t.Error("round 2 missing new bridge 4.22.9")
	}
	if _, ok := res2.state["reg.io/openshift/release-images:4.22.7-x86_64"]; ok {
		t.Error("round 2 must drop superseded bridge 4.22.7")
	}
	sig2 := is2.Annotations[bridgeKey]
	if sig2 == "" || sig2 == sig1 {
		t.Fatalf("expected bridge cache annotation to invalidate: sig1=%s sig2=%s", sig1, sig2)
	}

	// Round 3: Cincinnati publishes direct edge 4.22.5 -> 5.0.0 -> bridge no longer needed.
	mu.Lock()
	phase = 3
	mu.Unlock()
	is3 := is2.DeepCopy()
	res3, err := m.resolveImageSetWithResult(context.Background(), is3, mt, res2.state)
	if err != nil {
		t.Fatalf("round 3 error = %v", err)
	}
	if _, ok := res3.state["reg.io/openshift/release-images:4.22.9-x86_64"]; ok {
		t.Error("round 3 must drop bridge 4.22.9 once direct edge is available")
	}
	if sig3 := is3.Annotations[bridgeKey]; sig3 == "" || sig3 == sig2 {
		t.Fatalf("expected bridge cache annotation to update for direct path: sig2=%s sig3=%s", sig2, sig3)
	}
}

func TestCrossMajorBridge_UnavailablePathSurfacesStatusWarning(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("channel") {
		case testChannel422:
			_ = json.NewEncoder(w).Encode(release.Graph{
				Nodes: []release.Node{{Version: "4.22.0", Image: "quay.io/ocp/release@sha256:4220"}},
			})
		case testChannel50:
			_ = json.NewEncoder(w).Encode(release.Graph{
				Nodes: []release.Node{{Version: "5.0.0", Image: "quay.io/ocp/release@sha256:5000"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	origURL := release.OcpUpdateURL
	release.OcpUpdateURL = srv.URL
	defer func() { release.OcpUpdateURL = origURL }()

	is := &mirrorv1alpha1.ImageSet{
		ObjectMeta: metav1.ObjectMeta{Name: "no-path-is", Namespace: "default", Generation: 3},
		Spec: mirrorv1alpha1.ImageSetSpec{
			Mirror: mirrorv1alpha1.Mirror{
				Platform: mirrorv1alpha1.Platform{
					Architectures: []string{"amd64"},
					Channels: []mirrorv1alpha1.ReleaseChannel{
						{Name: "stable-4.22", MaxVersion: "4.22.0", SkipSignatureVerification: true},
						{Name: "stable-5.0", MaxVersion: "5.0.0", SkipSignatureVerification: true},
					},
				},
			},
		},
	}
	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "mt", Namespace: "default"},
		Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.io", ImageSets: []string{"no-path-is"}},
	}

	m, c := newCrossMajorTestManager(t, is, mt)
	res, err := m.resolveImageSetWithResult(context.Background(), is.DeepCopy(), mt, imagestate.ImageState{})
	if err != nil {
		t.Fatalf("resolveImageSetWithResult() error = %v", err)
	}
	if len(res.warnings) != 1 || !strings.Contains(res.warnings[0], release.ReasonNoUpgradePath) {
		t.Fatalf("warnings = %v, want 1 NoUpgradePath warning", res.warnings)
	}
	// Selected releases are still queued even without an upgrade path.
	if len(res.state) != 2 {
		t.Fatalf("expected 2 selected releases in state, got %d", len(res.state))
	}

	// Publish status and verify UpgradePathReady=False (NoUpgradePath) and Ready warning.
	m.mu.Lock()
	m.setUpgradePathStateLocked(is.Name, upgradePathState{hasCrossMajor: res.hasCrossMajor, warnings: res.warnings})
	ok := m.updateImageSetStatusLocked(context.Background(), mt, is.DeepCopy(), res.state, true)
	m.mu.Unlock()
	if !ok {
		t.Fatal("updateImageSetStatusLocked returned false")
	}

	got := &mirrorv1alpha1.ImageSet{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(is), got); err != nil {
		t.Fatalf("get ImageSet: %v", err)
	}
	ts := got.Status.TargetStatus(mt.Name)
	if ts == nil {
		t.Fatal("missing target status")
	}
	upCond := apimeta.FindStatusCondition(ts.Conditions, conditionUpgradePathReady)
	if upCond == nil || upCond.Status != metav1.ConditionFalse || upCond.Reason != reasonNoUpgradePath {
		t.Fatalf("UpgradePathReady = %+v, want False/NoUpgradePath", upCond)
	}
	readyCond := apimeta.FindStatusCondition(ts.Conditions, conditionReady)
	if readyCond == nil || readyCond.Reason != reasonCollectedWithWarnings || !strings.Contains(readyCond.Message, release.ReasonNoUpgradePath) {
		t.Fatalf("Ready = %+v, want CollectedWithWarnings containing NoUpgradePath", readyCond)
	}
}

func TestCrossMajorBridge_TransientProbeErrorPreservesExistingWarning(t *testing.T) {
	var mu sync.Mutex
	failTargetChannel := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("channel") {
		case testChannel422:
			_ = json.NewEncoder(w).Encode(release.Graph{
				Nodes: []release.Node{{Version: "4.22.0", Image: "quay.io/ocp/release@sha256:4220"}},
			})
		case testChannel50:
			mu.Lock()
			fail := failTargetChannel
			mu.Unlock()
			if fail {
				http.Error(w, "upstream cincinnati timeout", http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(release.Graph{
				Nodes: []release.Node{{Version: "5.0.0", Image: "quay.io/ocp/release@sha256:5000"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	origURL := release.OcpUpdateURL
	release.OcpUpdateURL = srv.URL
	defer func() { release.OcpUpdateURL = origURL }()

	is := &mirrorv1alpha1.ImageSet{
		ObjectMeta: metav1.ObjectMeta{Name: "transient-probe-is", Namespace: "default", Generation: 1},
		Spec: mirrorv1alpha1.ImageSetSpec{
			Mirror: mirrorv1alpha1.Mirror{
				Platform: mirrorv1alpha1.Platform{
					Architectures: []string{"amd64"},
					Channels: []mirrorv1alpha1.ReleaseChannel{
						{Name: "stable-4.22", MaxVersion: "4.22.0", SkipSignatureVerification: true},
						{Name: "stable-5.0", MaxVersion: "5.0.0", SkipSignatureVerification: true},
					},
				},
			},
		},
	}
	mt := &mirrorv1alpha1.MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{Name: "mt", Namespace: "default"},
		Spec:       mirrorv1alpha1.MirrorTargetSpec{Registry: "reg.io", ImageSets: []string{"transient-probe-is"}},
	}

	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = mirrorv1alpha1.AddToScheme(scheme)
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&mirrorv1alpha1.ImageSet{}, &mirrorv1alpha1.MirrorTarget{}).
		WithObjects(is, mt).
		Build()
	m := NewWithClients(c, k8sfake.NewClientset(), "mt", "default", "worker:latest", "", scheme)

	// First reconcile: both channels probe cleanly, no upgrade path -> warning recorded.
	if err := m.reconcile(context.Background()); err != nil {
		t.Fatalf("first reconcile error = %v", err)
	}

	got := &mirrorv1alpha1.ImageSet{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(is), got); err != nil {
		t.Fatalf("get ImageSet after first reconcile: %v", err)
	}
	ts := got.Status.TargetStatus(mt.Name)
	if ts == nil {
		t.Fatal("missing target status after first reconcile")
	}
	upCond := apimeta.FindStatusCondition(ts.Conditions, conditionUpgradePathReady)
	if upCond == nil || upCond.Status != metav1.ConditionFalse || upCond.Reason != reasonNoUpgradePath {
		t.Fatalf("first reconcile UpgradePathReady = %+v, want False/NoUpgradePath", upCond)
	}
	readyCond := apimeta.FindStatusCondition(ts.Conditions, conditionReady)
	if readyCond == nil || readyCond.Reason != reasonCollectedWithWarnings {
		t.Fatalf("first reconcile Ready = %+v, want CollectedWithWarnings", readyCond)
	}

	// Simulate a transient probe error on stable-5.0 and trigger another resolve.
	mu.Lock()
	failTargetChannel = true
	mu.Unlock()
	got.Annotations = map[string]string{mirrorv1alpha1.RecollectAnnotation: "retry-1"}
	if err := c.Update(context.Background(), got); err != nil {
		t.Fatalf("update ImageSet with recollect annotation: %v", err)
	}

	if err := m.reconcile(context.Background()); err != nil {
		t.Fatalf("second reconcile error = %v", err)
	}

	got2 := &mirrorv1alpha1.ImageSet{}
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(is), got2); err != nil {
		t.Fatalf("get ImageSet after transient error: %v", err)
	}
	ts2 := got2.Status.TargetStatus(mt.Name)
	if ts2 == nil {
		t.Fatal("missing target status after transient error")
	}
	upCond2 := apimeta.FindStatusCondition(ts2.Conditions, conditionUpgradePathReady)
	if upCond2 == nil || upCond2.Status != metav1.ConditionFalse || upCond2.Reason != reasonNoUpgradePath {
		t.Fatalf("transient probe error cleared UpgradePathReady: got %+v, want False/NoUpgradePath", upCond2)
	}
	readyCond2 := apimeta.FindStatusCondition(ts2.Conditions, conditionReady)
	if readyCond2 == nil || readyCond2.Reason != reasonCollectedWithWarnings {
		t.Fatalf("transient probe error cleared Ready warning: got %+v, want CollectedWithWarnings", readyCond2)
	}
}
