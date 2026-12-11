package imagestate

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

// saveV2 writes state the way releases up to v0.1.15 did.
func saveV2(ctx context.Context, c client.Client, namespace, cmName string, state ImageState, annotations map[string]string, owner metav1.Object, scheme *runtime.Scheme) error {
	data, err := encodeGzipJSON(state)
	if err != nil {
		return err
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: cmName, Namespace: namespace, Annotations: map[string]string{FormatAnnotation: FormatPerImageSet}},
		BinaryData: map[string][]byte{legacyStateDataKey: data},
	}
	for k, v := range annotations {
		cm.Annotations[k] = v
	}
	if owner != nil {
		if err := controllerutil.SetControllerReference(owner, cm, scheme); err != nil {
			return err
		}
	}
	return c.Create(ctx, cm)
}

func roundTrip(t *testing.T, state ImageState) ImageState {
	t.Helper()
	data, err := encode(state)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decode(&corev1.ConfigMap{BinaryData: map[string][]byte{stateDataKey: data}})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

const hexA = "0afe0dad0afe0dad0afe0dad0afe0dad0afe0dad0afe0dad0afe0dad0afe0dad"

func TestSnapshot_RoundTripIsLossless(t *testing.T) {
	at := metav1.NewTime(time.Unix(1_790_000_000, 0))
	full := &ImageEntry{
		Source: "quay.io/o/r@sha256:" + hexA, State: "Failed", LastError: "boom", RetryCount: 3,
		Origin: OriginOperator, EntrySig: "sig", OriginRef: "cat:v1 [a, b] — b.v1, b.v2", Catalog: "cat:v1",
		IsBundleImage: true, PermanentlyFailed: true, NextRetryAt: &at, SignatureVerified: true,
		SourceDigest: "sha256:" + hexA, Architectures: []string{"amd64", "arm64"}, ArchRetryCount: 2, ArchNextRetryAt: &at,
	}
	// A field added to ImageEntry must be added to the snapshot as well.
	for v, i := reflect.ValueOf(*full), 0; i < v.NumField(); i++ {
		if v.Field(i).IsZero() {
			t.Fatalf("set %s in this test and store it in the snapshot", v.Type().Field(i).Name)
		}
	}

	tests := map[string]struct {
		dest  string
		entry ImageEntry
	}{
		"all fields":                  {"reg.io/o/r:sha256-" + hexA, *full},
		"default state":               {"reg.io/o/r:sha256-" + hexA, ImageEntry{Source: "quay.io/o/r@sha256:" + hexA, State: "Mirrored"}},
		"empty state":                 {"reg.io/a:v1", ImageEntry{Source: "a:v1"}},
		"tag source":                  {"reg.io/a:v1", ImageEntry{Source: "a:v1", State: "Pending"}},
		"source with tag and digest":  {"reg.io:5000/x/a:sha256-" + hexA, ImageEntry{Source: "q.io:1/a:v1@sha256:" + hexA, State: "Mirrored"}},
		"digest source, other tag":    {"reg.io/a:4.18.1-x86_64", ImageEntry{Source: "q.io/a@sha256:" + hexA, State: "Mirrored"}},
		"digest tag of another image": {"reg.io/a:sha256-ffff", ImageEntry{Source: "q.io/a@sha256:" + hexA, State: "Mirrored"}},
		"flattened destination":       {"reg.io/x-y-z:sha256-" + hexA, ImageEntry{Source: "q.io/x/y/z@sha256:" + hexA, State: "Mirrored"}},
		"helm chart":                  {"reg.io/charts/r/c:1.0", ImageEntry{Source: "https://x/c.tgz", State: "Mirrored", Origin: OriginHelmChart}},
		"empty digest":                {"reg.io/a:sha256-", ImageEntry{Source: "q.io/a@sha256:", State: "Mirrored"}},
		"originRef without bundles":   {"reg.io/a:v1", ImageEntry{Source: "a", State: "Mirrored", OriginRef: "stable-4.18 [amd64]"}},
		"originRef, dangling dash":    {"reg.io/a:v1", ImageEntry{Source: "a", State: "Mirrored", OriginRef: "cat — "}},
		"originRef, two dashes":       {"reg.io/a:v1", ImageEntry{Source: "a", State: "Mirrored", OriginRef: "a — b — c"}},
	}
	all := ImageState{}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got := roundTrip(t, ImageState{tt.dest: &tt.entry})
			if len(got) != 1 || !reflect.DeepEqual(got[tt.dest], &tt.entry) {
				t.Errorf("got  %+v\nwant %+v", got[tt.dest], tt.entry)
			}
		})
		all[tt.dest+"/"+strings.ReplaceAll(name, " ", "-")] = &tt.entry
	}
	if got := roundTrip(t, all); !reflect.DeepEqual(got, all) {
		t.Error("combined state changed in the round trip")
	}
	if got := roundTrip(t, ImageState{"nil": nil}); len(got) != 0 {
		t.Errorf("nil entry decoded as %v", got)
	}
}

// What v0.1.15 saved is still read, and the first save replaces it.
func TestLoad_ReadsV2AndSaveReplacesIt(t *testing.T) {
	ctx := context.Background()
	c := newFakeClient().Build()
	want := ImageState{"reg.io/a:sha256-" + hexA: {Source: "q.io/a@sha256:" + hexA, State: "Failed", RetryCount: 2}}
	name := ConfigMapName("mt", "is")
	if err := saveV2(ctx, c, "ns", name, want, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"v2", "v3"} {
		got, err := Load(ctx, c, "ns", "mt", "is")
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: got %v, err %v", step, got, err)
		}
		if err := Save(ctx, c, "ns", "mt", "is", got, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	cm := &corev1.ConfigMap{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: "ns", Name: name}, cm); err != nil {
		t.Fatal(err)
	}
	if _, old := cm.BinaryData[legacyStateDataKey]; old || len(cm.BinaryData[stateDataKey]) == 0 {
		t.Errorf("keys after saving: %v", reflect.ValueOf(cm.BinaryData).MapKeys())
	}
}

func TestDecode_RejectsInvalidSnapshot(t *testing.T) {
	bad := 7
	for name, s := range map[string]*snapshot{
		"unknown version": {Version: 4},
		"unknown spec":    {Version: 3, Entries: []snapshotEntry{{Dest: "d"}}},
		"unknown repo":    {Version: 3, Specs: []snapshotSpec{{}}, Entries: []snapshotEntry{{Repo: &bad}}},
	} {
		data, err := encodeGzipJSON(s)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := decode(&corev1.ConfigMap{BinaryData: map[string][]byte{stateDataKey: data}}); err == nil {
			t.Errorf("%s: decoded as %v", name, got)
		}
	}
	if _, err := decode(&corev1.ConfigMap{BinaryData: map[string][]byte{stateDataKey: []byte("not gzip")}}); err == nil {
		t.Error("broken data: no error")
	}
}

// operatorState resembles a resolved operator ImageSet: few spec entries with
// long package lists, several hundred repositories, unique digests.
func operatorState(images int) ImageState {
	r := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // reproducible test data
	word := func() string {
		b := make([]byte, 4+r.IntN(7))
		for i := range b {
			b[i] = byte('a' + r.IntN(26))
		}
		return string(b)
	}
	list := func(n int, gen func() string) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = gen()
		}
		return out
	}
	digest := func() string {
		return fmt.Sprintf("%016x%016x%016x%016x", r.Uint64(), r.Uint64(), r.Uint64(), r.Uint64())
	}
	repos := list(images/5+1, func() string { return word() + "/" + word() + "-" + word() + "-rhel9" })
	bundles := list(images/9+1, func() string { return fmt.Sprintf("%s-operator.v%d.%d.%d", word(), r.IntN(9), r.IntN(20), r.IntN(20)) })
	specs := make([]ImageEntry, 0, 3)
	for _, cat := range []string{"redhat", "certified", "marketplace"} {
		ref := "registry.redhat.io/redhat/" + cat + "-operator-index:v4.20"
		specs = append(specs, ImageEntry{State: "Mirrored", Origin: OriginOperator, EntrySig: digest(), Catalog: ref,
			OriginRef: ref + " [" + strings.Join(list(95, word), ", ") + "]"})
	}
	state := make(ImageState, images)
	for range images {
		e, repo, d := specs[r.IntN(len(specs))], repos[r.IntN(len(repos))], digest()
		e.Source = "registry.redhat.io/" + repo + "@sha256:" + d
		e.OriginRef += " — " + bundles[r.IntN(len(bundles))]
		state["registry.example.com:5000/mirror/"+repo+":sha256-"+d] = &e
	}
	return state
}

func TestEncode_DeterministicAndSmaller(t *testing.T) {
	state := operatorState(3764)
	v3, err := encode(state)
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := encode(roundTrip(t, state)); !bytes.Equal(v3, again) {
		t.Error("encoding the same state twice differs")
	}
	v2, err := encodeGzipJSON(state)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d images: v2 %d bytes, v3 %d bytes (%.1f %%, %.1f bytes per image)", len(state), len(v2), len(v3),
		100*float64(len(v3))/float64(len(v2)), float64(len(v3))/float64(len(state)))
	if len(v3)*100 > len(v2)*75 {
		t.Errorf("v3 is %d bytes, v2 %d", len(v3), len(v2))
	}
}

func BenchmarkEncode(b *testing.B) {
	state := operatorState(20_000)
	for b.Loop() {
		if _, err := encode(state); err != nil {
			b.Fatal(err)
		}
	}
}
