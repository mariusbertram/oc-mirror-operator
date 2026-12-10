package resourceapi

import (
	"encoding/json"
	"testing"

	mirrorv1alpha1 "github.com/mariusbertram/oc-mirror-operator/api/v1alpha1"
)

func TestScannerSettingsRoundTrip(t *testing.T) {
	for _, raw := range []string{`{}`, `{"version":"4.11.0"}`, `{"versions":["4.10.3","4.11.0"]}`, `{"version":"4.10","versions":["4.11"]}`, `null`} {
		t.Run(raw, func(t *testing.T) {
			spec := mirrorv1alpha1.MirrorTargetSpec{Registry: "example.test", ACSScannerDB: &mirrorv1alpha1.ACSScannerDB{Version: "old"}}
			apply, err := parseMirrorTargetSpecPatch([]byte(`{"acsScannerDB":` + raw + `}`))
			if err != nil {
				t.Fatal(err)
			}
			apply(&spec)
			data, err := json.Marshal(spec.ACSScannerDB)
			if err != nil || string(data) != raw || spec.Registry != "example.test" {
				t.Fatalf("round trip: %s (%v)", data, err)
			}
		})
	}
}
