package main

import "testing"

func TestDeletionTargetUsesNamespacedAPIPath(t *testing.T) {
	for _, tc := range []struct {
		name, objectKind, kind, path string
	}{
		{"service", "Service", "service", "/api/v1/namespaces/develop/services/probe"},
		{"network policy", "NetworkPolicy", "networkpolicy", "/apis/networking.k8s.io/v1/namespaces/develop/networkpolicies/probe"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			object := fields{
				"kind":     tc.objectKind,
				"metadata": map[string]any{"name": "probe", "uid": "uid-1", "namespace": "develop"},
			}
			kind, name, uid, path, err := deletionTarget(object)
			if err != nil {
				t.Fatal(err)
			}
			if kind != tc.kind || name != "probe" || uid != "uid-1" || path != tc.path {
				t.Fatalf("deletionTarget() = %q, %q, %q, %q", kind, name, uid, path)
			}
		})
	}
}

func TestDeletionTargetRejectsObjectsOutsideDevelop(t *testing.T) {
	object := fields{
		"kind":     "NetworkPolicy",
		"metadata": map[string]any{"name": "probe", "uid": "uid-1", "namespace": "rh-qa"},
	}
	if _, _, _, _, err := deletionTarget(object); err == nil {
		t.Fatal("deletionTarget() accepted an object outside develop")
	}
}
