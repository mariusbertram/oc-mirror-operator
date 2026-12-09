package v1alpha1

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func mtAt(name string, created time.Time, imageSets ...string) MirrorTarget {
	return MirrorTarget{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", CreationTimestamp: metav1.NewTime(created)},
		Spec:       MirrorTargetSpec{ImageSets: imageSets},
	}
}

func TestImageSetOwner(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	deleting := mtAt("a-deleting", t0, "is")
	now := metav1.NewTime(t1)
	deleting.DeletionTimestamp = &now

	tests := []struct {
		name    string
		targets []MirrorTarget
		want    string
	}{
		{"no targets", nil, ""},
		{"not referenced", []MirrorTarget{mtAt("a", t0, "other")}, ""},
		{"single owner", []MirrorTarget{mtAt("a", t0, "other"), mtAt("b", t1, "is")}, "b"},
		{"oldest wins", []MirrorTarget{mtAt("young", t1, "is"), mtAt("old", t0, "is")}, "old"},
		{"same second: name decides", []MirrorTarget{mtAt("mt-b", t0, "is"), mtAt("mt-a", t0, "is")}, "mt-a"},
		{"deleting owner keeps it", []MirrorTarget{mtAt("b", t1, "is"), deleting}, "a-deleting"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ImageSetOwner(tt.targets, "is")
			name := ""
			if got != nil {
				name = got.Name
			}
			if name != tt.want {
				t.Fatalf("owner = %q, want %q", name, tt.want)
			}
		})
	}
}

func TestTargetStatus(t *testing.T) {
	var st ImageSetStatus
	if st.TargetStatus("a") != nil {
		t.Fatal("empty status has no entries")
	}
	a := st.EnsureTargetStatus("a")
	a.TotalImages = 3
	if got := st.EnsureTargetStatus("a"); got.TotalImages != 3 || len(st.Targets) != 1 {
		t.Fatalf("EnsureTargetStatus must return the existing entry, got %+v (%d entries)", got, len(st.Targets))
	}
	st.EnsureTargetStatus("b")
	if len(st.Targets) != 2 || st.TargetStatus("b") == nil || st.TargetStatus("a").TotalImages != 3 {
		t.Fatalf("targets = %+v", st.Targets)
	}
}
