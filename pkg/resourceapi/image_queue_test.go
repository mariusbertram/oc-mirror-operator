package resourceapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/mux"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
	"github.com/mariusbertram/oc-mirror-operator/pkg/mirror/imagestate"
)

func TestImageQueue(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = mirrorv1alpha1.AddToScheme(scheme)
	mt := &mirrorv1alpha1.MirrorTarget{ObjectMeta: metav1.ObjectMeta{Name: "target", Namespace: "ns"}, Spec: mirrorv1alpha1.MirrorTargetSpec{ImageSets: []string{"ok", "bad"}}}
	bad := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: imagestate.ConfigMapName("target", "bad"), Namespace: "ns"}, BinaryData: map[string][]byte{"images.json.gz": []byte("bad gzip")}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(mt, bad).Build()
	next := metav1.Now()
	state := imagestate.ImageState{"a": {State: "Pending"}, "b": {State: "Failed", NextRetryAt: &next}, "c": {State: "Failed", PermanentlyFailed: true}}
	if err := imagestate.SaveRaw(context.Background(), c, "ns", imagestate.ConfigMapName("target", "ok"), state, nil, nil); err != nil {
		t.Fatal(err)
	}
	s := NewServerForTest(c, "ns")
	h := sha256.Sum256([]byte("viewer"))
	s.tokenClients.Store(hex.EncodeToString(h[:]), &tokenClientEntry{c: c, expiresAt: time.Now().Add(time.Hour)})
	router := mux.NewRouter()
	s.RegisterAPIRoutes(router)
	for _, tc := range []struct {
		q           string
		total       int
		first       string
		unavailable int
	}{
		{"?limit=1&offset=1", 3, "retry", 1}, {"?imageSet=ok&state=permanent", 1, "permanent", 0}, {"?imageSet=ok&state=queued", 1, "queued", 0}, {"?target=other", 0, "", 0}, {"?imageSet=bad", 0, "", 1},
	} {
		t.Run(tc.q, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/image-queue"+tc.q, nil)
			req.Header.Set("Authorization", "Bearer viewer")
			rr := httptest.NewRecorder()
			router.ServeHTTP(rr, req)
			var got imageQueuePage
			if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &got) != nil || got.Total != tc.total || len(got.Unavailable) != tc.unavailable {
				t.Fatalf("response: %d %s", rr.Code, rr.Body.String())
			}
			if tc.first != "" && (len(got.Rows) != 1 || got.Rows[0].QueueState != tc.first) {
				t.Fatalf("rows: %+v", got.Rows)
			}
		})
	}
}
