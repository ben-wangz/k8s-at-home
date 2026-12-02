package installation

import "testing"

func TestPersistentClaimsFollowEffectiveStorageConfiguration(t *testing.T) {
	for _, backend := range []string{"filesystem", "s3"} {
		for _, registry := range []string{"filesystem", "s3"} {
			for _, sqliteEnabled := range []bool{true, false} {
				values := map[string]any{
					"storage": map[string]any{
						"backend": backend,
						"state":   map[string]any{"backend": "sqlite", "sqlite": map[string]any{"enabled": sqliteEnabled, "size": "12Gi"}},
					},
					"backend":  map[string]any{"persistence": map[string]any{"enabled": true, "size": "20Gi"}},
					"registry": map[string]any{"storage": map[string]any{"type": registry, "filesystem": map[string]any{"enabled": true, "size": "100Gi"}}},
				}
				expected, err := expectedPersistentClaims(values, "test-registry-hub")
				if err != nil {
					t.Fatal(err)
				}
				if (expected["test-registry-hub-backend"].Size == "20Gi") != (backend == "filesystem") ||
					(expected["test-registry-hub-registry"].Size == "100Gi") != (registry == "filesystem") ||
					(expected["test-registry-hub-state"].Size == "12Gi") != sqliteEnabled {
					t.Fatalf("incorrect claims for %s/%s/sqlite=%t: %v", backend, registry, sqliteEnabled, expected)
				}
			}
		}
	}
	if _, err := expectedPersistentClaims(nil, "test"); err == nil {
		t.Fatal("unknown storage configuration accepted")
	}
}

func TestPersistentClaimsIncludeBundledPostgreSQL(t *testing.T) {
	values := map[string]any{
		"storage": map[string]any{
			"backend": "s3",
			"state":   map[string]any{"backend": "postgres"},
		},
		"registry": map[string]any{"storage": map[string]any{
			"type": "s3", "filesystem": map[string]any{"enabled": true},
		}},
		"postgresql": map[string]any{"enabled": true, "primary": map[string]any{
			"persistence": map[string]any{"enabled": true, "size": "10Gi"},
		}},
	}
	claims, err := expectedPersistentClaims(values, "rh-pg-test-registry-hub")
	if err != nil || len(claims) != 1 || claims["data-rh-pg-test-postgresql-0"].Size != "10Gi" {
		t.Fatalf("PostgreSQL claims = %v, %v", claims, err)
	}
}

func TestPersistentClaimsIncludeOnlyEnabledChartManagedVolumes(t *testing.T) {
	sqlite := map[string]any{"enabled": true, "size": "12Gi"}
	values := map[string]any{
		"storage": map[string]any{"backend": "filesystem", "state": map[string]any{"backend": "sqlite", "sqlite": sqlite}},
		"backend": map[string]any{"persistence": map[string]any{"enabled": false, "size": "20Gi"}},
		"registry": map[string]any{"storage": map[string]any{
			"type": "filesystem", "filesystem": map[string]any{"enabled": true, "existingClaim": "registry-existing", "size": "100Gi"},
		}},
	}
	claims, err := expectedPersistentClaims(values, "test")
	if err != nil || len(claims) != 1 || claims["test-state"].Size != "12Gi" {
		t.Fatalf("claims = %v, %v", claims, err)
	}
}
