/*
Copyright 2026 Marius Bertram.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	rbacv1 "k8s.io/api/rbac/v1"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	sigyaml "sigs.k8s.io/yaml"
)

type csvInstallMode struct {
	Type      string `json:"type"`
	Supported bool   `json:"supported"`
}

type csvPermission struct {
	ServiceAccountName string              `json:"serviceAccountName"`
	Rules              []rbacv1.PolicyRule `json:"rules"`
}

type csvManifest struct {
	Spec struct {
		Install struct {
			Spec struct {
				Permissions        []csvPermission `json:"permissions"`
				ClusterPermissions []csvPermission `json:"clusterPermissions"`
			} `json:"spec"`
		} `json:"install"`
		InstallModes []csvInstallMode `json:"installModes"`
	} `json:"spec"`
}

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	return root
}

func loadCSV(t *testing.T, relPath string) csvManifest {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), relPath))
	if err != nil {
		t.Fatalf("read %s: %v", relPath, err)
	}
	var csv csvManifest
	if err := sigyaml.Unmarshal(data, &csv); err != nil {
		t.Fatalf("unmarshal %s: %v", relPath, err)
	}
	return csv
}

func decodeYAMLDocs(t *testing.T, relPath string) [][]byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(repoRoot(t), relPath))
	if err != nil {
		t.Fatalf("read %s: %v", relPath, err)
	}
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	var docs [][]byte
	for {
		var raw map[string]any
		err := dec.Decode(&raw)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("decode %s: %v", relPath, err)
		}
		if len(raw) == 0 {
			continue
		}
		encoded, err := sigyaml.Marshal(raw)
		if err != nil {
			t.Fatalf("re-marshal doc from %s: %v", relPath, err)
		}
		docs = append(docs, encoded)
	}
	return docs
}

func TestCSVInstallModesOwnNamespaceOnly(t *testing.T) {
	paths := []string{
		"config/manifests/bases/oc-mirror.clusterserviceversion.yaml",
		"bundle/manifests/oc-mirror.clusterserviceversion.yaml",
	}

	want := map[string]bool{
		"OwnNamespace":    true,
		"SingleNamespace": false,
		"MultiNamespace":  false,
		"AllNamespaces":   false,
	}

	for _, relPath := range paths {
		t.Run(relPath, func(t *testing.T) {
			csv := loadCSV(t, relPath)
			seen := make(map[string]bool, len(csv.Spec.InstallModes))
			for _, mode := range csv.Spec.InstallModes {
				expected, known := want[mode.Type]
				if !known {
					t.Errorf("unexpected installMode %q (supported=%v)", mode.Type, mode.Supported)
					continue
				}
				if mode.Supported != expected {
					t.Errorf("installMode %q supported=%v, want %v", mode.Type, mode.Supported, expected)
				}
				seen[mode.Type] = true
			}
			for modeType := range want {
				if !seen[modeType] {
					t.Errorf("missing installMode %q", modeType)
				}
			}
		})
	}
}

func TestBundleCSVClusterPermissionsLeastPrivilege(t *testing.T) {
	csv := loadCSV(t, "bundle/manifests/oc-mirror.clusterserviceversion.yaml")

	forbiddenClusterResources := map[string]bool{
		"secrets":                true,
		"pods":                   true,
		"deployments":            true,
		"jobs":                   true,
		"roles":                  true,
		"rolebindings":           true,
		"mirrortargets":          true,
		"imagesets":              true,
		"mirrorexports":          true,
		"persistentvolumeclaims": true,
		"services":               true,
		"serviceaccounts":        true,
		"ingresses":              true,
		"routes":                 true,
		"routes/custom-host":     true,
		"httproutes":             true,
		"networkpolicies":        true,
		"servicemonitors":        true,
		"prometheusrules":        true,
	}

	if len(csv.Spec.Install.Spec.ClusterPermissions) == 0 {
		t.Fatal("expected clusterPermissions in bundle CSV")
	}

	for _, perm := range csv.Spec.Install.Spec.ClusterPermissions {
		for _, rule := range perm.Rules {
			for _, res := range rule.Resources {
				if forbiddenClusterResources[res] {
					t.Errorf("clusterPermissions for %q must not grant access to namespaced resource %q (verbs=%v)",
						perm.ServiceAccountName, res, rule.Verbs)
				}
				if res == "configmaps" {
					for _, forbiddenVerb := range []string{"list", "watch", "delete", "*"} {
						if slices.Contains(rule.Verbs, forbiddenVerb) {
							t.Errorf("clusterPermissions configmaps rule must not grant %q (verbs=%v)",
								forbiddenVerb, rule.Verbs)
						}
					}
					for _, scopedVerb := range []string{"get", "update", "patch"} {
						if slices.Contains(rule.Verbs, scopedVerb) {
							if !slices.Equal(rule.ResourceNames, []string{dashboardConfigMapName}) {
								t.Errorf("clusterPermissions configmaps verb %q must be restricted to resourceNames=[%s], got %v",
									scopedVerb, dashboardConfigMapName, rule.ResourceNames)
							}
						}
					}
				}
			}
		}
	}

	// Verify namespace-scoped permissions carry mirror credentials/workloads and no cluster-scoped resources.
	hasSecrets := false
	hasMirrorTargets := false
	for _, perm := range csv.Spec.Install.Spec.Permissions {
		for _, rule := range perm.Rules {
			for _, res := range rule.Resources {
				if res == "consoleplugins" || res == "clusteroperators" {
					t.Errorf("namespace-scoped permissions for %q must not include cluster-scoped resource %q",
						perm.ServiceAccountName, res)
				}
				if res == "secrets" {
					hasSecrets = true
				}
				if res == "mirrortargets" {
					hasMirrorTargets = true
				}
			}
		}
	}
	if !hasSecrets {
		t.Error("expected namespace-scoped permissions to include secrets for install-namespace mirroring")
	}
	if !hasMirrorTargets {
		t.Error("expected namespace-scoped permissions to include mirrortargets")
	}
}

const (
	rbacKindRole               = "Role"
	rbacKindRoleBinding        = "RoleBinding"
	rbacKindClusterRole        = "ClusterRole"
	rbacKindClusterRoleBinding = "ClusterRoleBinding"
)

func TestRBACManifestRoleSeparation(t *testing.T) {
	t.Run("manager-role is a namespace-scoped Role without monitoring or cluster-scoped resources", assertManagerRoleManifest)
	t.Run("monitoring_role.yaml isolates optional monitoring permissions", assertMonitoringRoleManifest)
	t.Run("cluster_permissions.yaml grants no secrets or configmaps", assertClusterPermissionsManifest)
}

func assertManagerRoleManifest(t *testing.T) {
	docs := decodeYAMLDocs(t, "config/rbac/role.yaml")
	if len(docs) != 1 {
		t.Fatalf("expected 1 document in config/rbac/role.yaml, got %d", len(docs))
	}
	var role rbacv1.Role
	if err := sigyaml.Unmarshal(docs[0], &role); err != nil {
		t.Fatalf("unmarshal role.yaml: %v", err)
	}
	if role.Kind != rbacKindRole {
		t.Fatalf("config/rbac/role.yaml kind=%q, want %s", role.Kind, rbacKindRole)
	}
	if role.Namespace == "" {
		t.Error("config/rbac/role.yaml must declare a namespace")
	}
	for _, rule := range role.Rules {
		if slices.Contains(rule.APIGroups, "monitoring.coreos.com") {
			t.Errorf("manager-role must not contain optional monitoring.coreos.com rules: %+v", rule)
		}
		for _, res := range rule.Resources {
			if res == "consoleplugins" || res == "clusteroperators" {
				t.Errorf("manager-role must not contain cluster-scoped resource %q", res)
			}
		}
	}

	rbDocs := decodeYAMLDocs(t, "config/rbac/role_binding.yaml")
	if len(rbDocs) != 1 {
		t.Fatalf("expected 1 document in config/rbac/role_binding.yaml, got %d", len(rbDocs))
	}
	var rb rbacv1.RoleBinding
	if err := sigyaml.Unmarshal(rbDocs[0], &rb); err != nil {
		t.Fatalf("unmarshal role_binding.yaml: %v", err)
	}
	if rb.Kind != rbacKindRoleBinding || rb.RoleRef.Kind != rbacKindRole || rb.RoleRef.Name != "manager-role" {
		t.Errorf("role_binding.yaml must bind %s/manager-role, got kind=%q roleRef=%+v", rbacKindRole, rb.Kind, rb.RoleRef)
	}
}

func assertMonitoringRoleManifest(t *testing.T) {
	docs := decodeYAMLDocs(t, "config/rbac/monitoring_role.yaml")
	var foundRole, foundRoleBinding, foundClusterRole, foundClusterRoleBinding bool
	for _, doc := range docs {
		var meta struct {
			Kind string `json:"kind"`
		}
		if err := sigyaml.Unmarshal(doc, &meta); err != nil {
			t.Fatalf("unmarshal kind: %v", err)
		}
		switch meta.Kind {
		case rbacKindRole:
			foundRole = true
			assertMonitoringNamespaceRole(t, doc)
		case rbacKindRoleBinding:
			foundRoleBinding = true
		case rbacKindClusterRole:
			foundClusterRole = true
			assertMonitoringDashboardClusterRole(t, doc)
		case rbacKindClusterRoleBinding:
			foundClusterRoleBinding = true
		}
	}
	if !foundRole || !foundRoleBinding || !foundClusterRole || !foundClusterRoleBinding {
		t.Errorf("monitoring_role.yaml missing expected objects: role=%v rb=%v cr=%v crb=%v",
			foundRole, foundRoleBinding, foundClusterRole, foundClusterRoleBinding)
	}
}

func assertMonitoringNamespaceRole(t *testing.T, doc []byte) {
	t.Helper()
	var r rbacv1.Role
	if err := sigyaml.Unmarshal(doc, &r); err != nil {
		t.Fatalf("unmarshal Role: %v", err)
	}
	for _, rule := range r.Rules {
		if slices.Contains(rule.Resources, "secrets") {
			t.Error("monitoring-role must not grant secrets access")
		}
	}
}

func assertMonitoringDashboardClusterRole(t *testing.T, doc []byte) {
	t.Helper()
	var cr rbacv1.ClusterRole
	if err := sigyaml.Unmarshal(doc, &cr); err != nil {
		t.Fatalf("unmarshal ClusterRole: %v", err)
	}
	for _, rule := range cr.Rules {
		if slices.Contains(rule.Resources, "secrets") {
			t.Error("monitoring-dashboard-role must not grant secrets access")
		}
		for _, verb := range []string{"list", "watch", "delete"} {
			if slices.Contains(rule.Verbs, verb) {
				t.Errorf("monitoring-dashboard-role must not grant %q on configmaps", verb)
			}
		}
		for _, verb := range []string{"get", "update", "patch"} {
			if slices.Contains(rule.Verbs, verb) && !slices.Equal(rule.ResourceNames, []string{dashboardConfigMapName}) {
				t.Errorf("monitoring-dashboard-role verb %q must be restricted to [%s], got %v",
					verb, dashboardConfigMapName, rule.ResourceNames)
			}
		}
	}
}

func assertClusterPermissionsManifest(t *testing.T) {
	docs := decodeYAMLDocs(t, "config/rbac/cluster_permissions.yaml")
	for _, doc := range docs {
		var meta struct {
			Kind string `json:"kind"`
		}
		if err := sigyaml.Unmarshal(doc, &meta); err != nil {
			t.Fatalf("unmarshal kind: %v", err)
		}
		if meta.Kind != rbacKindClusterRole {
			continue
		}
		var cr rbacv1.ClusterRole
		if err := sigyaml.Unmarshal(doc, &cr); err != nil {
			t.Fatalf("unmarshal ClusterRole: %v", err)
		}
		for _, rule := range cr.Rules {
			for _, res := range rule.Resources {
				if res == "secrets" || res == "configmaps" {
					t.Errorf("cluster_permissions.yaml must not grant %q", res)
				}
			}
		}
	}
}
