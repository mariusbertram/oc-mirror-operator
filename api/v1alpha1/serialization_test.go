package v1alpha1

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	extensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"
)

func TestOptionalConfigSerialization(t *testing.T) {
	baselineMirror := Mirror{AdditionalImages: []AdditionalImage{{Name: "quay.io/org/image:v1"}}}
	emptyMirror := baselineMirror
	emptyMirror.Platform = Platform{Channels: []ReleaseChannel{}, Architectures: []string{}}
	emptyMirror.Helm = Helm{Repositories: []Repository{}, Local: []Chart{}}
	configuredMirror := baselineMirror
	configuredMirror.Platform.KubeVirtContainer = true
	configuredMirror.Helm.Repositories = []Repository{{Name: "example", URL: "https://example.test", Charts: []Chart{{Name: "chart"}}}}

	minimalTarget := MirrorTargetSpec{Registry: "example.test/mirror"}
	emptyTarget := minimalTarget
	emptyTarget.Manager = PodConfig{NodeSelector: map[string]string{}, Tolerations: []corev1.Toleration{}}
	emptyTarget.Worker.Resources = corev1.ResourceRequirements{Requests: corev1.ResourceList{}, Limits: corev1.ResourceList{}}

	configuredTarget := minimalTarget
	configuredTarget.ACSScannerDB = &ACSScannerDB{}    // Presence enables the legacy scanner database.
	configuredTarget.PollInterval = &metav1.Duration{} // Explicit zero disables polling.
	configuredTarget.WorkerStorage = &WorkerStorageConfig{StorageClassName: new(string)}
	configuredTarget.Manager.NodeSelector = map[string]string{"node-role.kubernetes.io/infra": ""}
	configuredTarget.Worker.Resources.Requests = corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("0")}

	cases := []struct {
		name    string
		object  any
		absent  [][]string
		present [][]string
		strings map[string][]string
	}{
		{
			name:   "ImageSet with no platform or Helm config",
			object: &ImageSet{Spec: ImageSetSpec{Mirror: baselineMirror}},
			absent: [][]string{{"spec", "mirror", "platform"}, {"spec", "mirror", "helm"}},
		},
		{
			name:   "MirrorExport with explicitly empty platform and Helm collections",
			object: &MirrorExport{Spec: MirrorExportSpec{Mirror: emptyMirror, Destination: MirrorExportDestination{Registry: "example.test/mirror"}}},
			absent: [][]string{{"spec", "mirror", "platform"}, {"spec", "mirror", "helm"}},
		},
		{
			name:    "ImageSet using KubeVirt and Helm",
			object:  &ImageSet{Spec: ImageSetSpec{Mirror: configuredMirror}},
			present: [][]string{{"spec", "mirror", "platform", "kubeVirtContainer"}, {"spec", "mirror", "helm", "repositories"}},
		},
		{
			name:   "MirrorTarget with no pod config",
			object: &MirrorTarget{Spec: minimalTarget},
			absent: [][]string{{"spec", "manager"}, {"spec", "worker"}, {"spec", "pollInterval"}},
		},
		{
			name:   "MirrorTarget with empty pod collections",
			object: &MirrorTarget{Spec: emptyTarget},
			absent: [][]string{{"spec", "manager"}, {"spec", "worker"}},
		},
		{
			name:    "MirrorTarget with real pod config and intentional empty or zero values",
			object:  &MirrorTarget{Spec: configuredTarget, Status: MirrorTargetStatus{ImageSetStatuses: []ImageSetStatusSummary{{Name: "missing", Found: false}}}},
			absent:  [][]string{{"spec", "manager", "resources"}},
			present: [][]string{{"spec", "acsScannerDB"}, {"status", "imageSetStatuses"}},
			strings: map[string][]string{
				"0s": {"spec", "pollInterval"},
				"0":  {"spec", "worker", "resources", "requests", "cpu"},
				"":   {"spec", "workerStorage", "storageClassName"},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(tc.object)
			if err != nil {
				t.Fatal(err)
			}
			var jsonObject map[string]any
			if err := json.Unmarshal(data, &jsonObject); err != nil {
				t.Fatal(err)
			}
			kubeObject, err := runtime.DefaultUnstructuredConverter.ToUnstructured(tc.object)
			if err != nil {
				t.Fatal(err)
			}
			for name, object := range map[string]map[string]any{"json": jsonObject, "unstructured": kubeObject} {
				for _, path := range tc.absent {
					if value, found, err := unstructured.NestedFieldNoCopy(object, path...); err != nil || found {
						t.Errorf("%s: expected %v to be omitted, got %v (err %v)", name, path, value, err)
					}
				}
				for _, path := range tc.present {
					if _, found, err := unstructured.NestedFieldNoCopy(object, path...); err != nil || !found {
						t.Errorf("%s: expected %v to be present (err %v)", name, path, err)
					}
				}
				for want, path := range tc.strings {
					if got, found, err := unstructured.NestedString(object, path...); err != nil || !found || got != want {
						t.Errorf("%s: %v = %q (present %v, err %v), want %q", name, path, got, found, err, want)
					}
				}
				if len(tc.strings) != 0 {
					statuses, _, _ := unstructured.NestedSlice(object, "status", "imageSetStatuses")
					if len(statuses) != 1 || statuses[0].(map[string]any)["found"] != false {
						t.Errorf("%s: explicit found:false was lost: %v", name, statuses)
					}
				}
			}
		})
	}
}

// Kubernetes structural defaulting can distinguish "{}" from a missing parent.
// Compare the values read by the controllers after applying the generated CRD
// defaults to both the legacy (empty object) and compact representation.
func TestOptionalConfigWithStructuralDefaults(t *testing.T) {
	cases := []struct {
		name      string
		emptyJSON string
		omitJSON  string
		object    func() any
	}{
		{
			name:      "imagesets",
			emptyJSON: `{"spec":{"mirror":{"platform":{},"helm":{}}}}`,
			omitJSON:  `{"spec":{"mirror":{}}}`,
			object:    func() any { return &ImageSet{} },
		},
		{
			name:      "mirrorexports",
			emptyJSON: `{"spec":{"mirror":{"platform":{},"helm":{}},"destination":{"registry":"example.test/mirror"}}}`,
			omitJSON:  `{"spec":{"mirror":{},"destination":{"registry":"example.test/mirror"}}}`,
			object:    func() any { return &MirrorExport{} },
		},
		{
			name:      "mirrortargets",
			emptyJSON: `{"spec":{"registry":"example.test/mirror","manager":{"resources":{}},"worker":{"resources":{}}}}`,
			omitJSON:  `{"spec":{"registry":"example.test/mirror"}}`,
			object:    func() any { return &MirrorTarget{} },
		},
		{
			name:      "mirrortargets",
			emptyJSON: `{"spec":{"registry":"example.test/mirror","manager":{"nodeSelector":{"node-role.kubernetes.io/infra":""},"resources":{}}}}`,
			omitJSON:  `{"spec":{"registry":"example.test/mirror","manager":{"nodeSelector":{"node-role.kubernetes.io/infra":""}}}}`,
			object:    func() any { return &MirrorTarget{} },
		},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			file := "mirror.openshift.io_" + tc.name + ".yaml"
			for _, dir := range []string{"../../config/crd/bases/", "../../bundle/manifests/"} {
				data, err := os.ReadFile(dir + file)
				if err != nil {
					t.Fatal(err)
				}
				var crd extensionsv1.CustomResourceDefinition
				if err := yaml.Unmarshal(data, &crd); err != nil {
					t.Fatal(err)
				}
				var props apiextensions.JSONSchemaProps
				if err := extensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(crd.Spec.Versions[0].Schema.OpenAPIV3Schema, &props, nil); err != nil {
					t.Fatal(err)
				}
				structural, err := schema.NewStructural(&props)
				if err != nil {
					t.Fatal(err)
				}
				decode := func(input string) any {
					t.Helper()
					var raw map[string]any
					if err := json.Unmarshal([]byte(input), &raw); err != nil {
						t.Fatal(err)
					}
					defaulting.Default(raw, structural)
					typed := tc.object()
					if err := runtime.DefaultUnstructuredConverter.FromUnstructured(raw, typed); err != nil {
						t.Fatal(err)
					}
					return typed
				}
				if empty, omitted := decode(tc.emptyJSON), decode(tc.omitJSON); !reflect.DeepEqual(empty, omitted) {
					t.Errorf("%s case %d: structural defaults produced different typed inputs:\nempty: %#v\nomitted: %#v", dir, i, empty, omitted)
				}
			}
		})
	}
}

// zeroChecker is implemented by the optional config structs serialized with
// omitzero.
type zeroChecker interface{ IsZero() bool }

// TestIsZeroCoversEveryField fails when a field is added to an omitzero
// struct without updating its IsZero method. Otherwise a value set only in
// the new field would be dropped during serialization.
func TestIsZeroCoversEveryField(t *testing.T) {
	for _, zero := range []zeroChecker{Platform{}, Helm{}, PodConfig{}} {
		typ := reflect.TypeOf(zero)
		if !zero.IsZero() {
			t.Errorf("%s{}.IsZero() = false, want true", typ.Name())
		}
		for _, path := range leafFieldPaths(typ, nil) {
			v := reflect.New(typ).Elem()
			setNonZero(t, v.FieldByIndex(path))
			if v.Interface().(zeroChecker).IsZero() {
				t.Errorf("%s with only field %s set: IsZero() = true, want false",
					typ.Name(), fieldPathName(typ, path))
			}
		}
	}
}

// leafFieldPaths returns the index path of every exported field, descending
// into nested structs that are not themselves leaves (slices, maps, scalars).
func leafFieldPaths(typ reflect.Type, prefix []int) [][]int {
	var paths [][]int
	for i := range typ.NumField() {
		f := typ.Field(i)
		if !f.IsExported() {
			continue
		}
		path := append(append([]int{}, prefix...), i)
		if f.Type.Kind() == reflect.Struct {
			paths = append(paths, leafFieldPaths(f.Type, path)...)
			continue
		}
		paths = append(paths, path)
	}
	return paths
}

func setNonZero(t *testing.T, v reflect.Value) {
	t.Helper()
	switch v.Kind() {
	case reflect.Bool:
		v.SetBool(true)
	case reflect.String:
		v.SetString("x")
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
	case reflect.Map:
		m := reflect.MakeMap(v.Type())
		m.SetMapIndex(reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem())
		v.Set(m)
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
	default:
		t.Fatalf("setNonZero: unsupported kind %s", v.Kind())
	}
}

func fieldPathName(typ reflect.Type, path []int) string {
	name := ""
	for _, i := range path {
		f := typ.Field(i)
		if name != "" {
			name += "."
		}
		name += f.Name
		typ = f.Type
	}
	return name
}
