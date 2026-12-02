package installation

import (
	"fmt"
	"strings"

	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

type persistentClaim struct {
	Size         string
	StorageClass string
}

func expectedPersistentClaims(values map[string]any, fullname string) (map[string]persistentClaim, error) {
	backendValues := testkit.Map(values["backend"])
	registryStorage := testkit.Map(testkit.Map(values["registry"])["storage"])
	storage := testkit.Map(values["storage"])
	backends := map[string]string{
		"backend":  testkit.String(storage["backend"]),
		"registry": testkit.String(registryStorage["type"]),
	}
	persistence := map[string]map[string]any{
		"backend":  testkit.Map(backendValues["persistence"]),
		"registry": testkit.Map(registryStorage["filesystem"]),
	}
	global := testkit.Map(values["global"])
	expected := map[string]persistentClaim{}
	for component, backend := range backends {
		switch backend {
		case "filesystem":
			volume := persistence[component]
			if createsPersistentClaim(volume) {
				expected[fullname+"-"+component] = claimFromValues(volume, global)
			}
		case "s3":
		default:
			return nil, fmt.Errorf("unsupported %s storage backend %q", component, backend)
		}
	}
	state := testkit.Map(storage["state"])
	sqlite := testkit.Map(state["sqlite"])
	if testkit.String(state["backend"]) == "sqlite" && createsPersistentClaim(sqlite) {
		expected[fullname+"-state"] = claimFromValues(sqlite, global)
	}
	postgres := testkit.Map(values["postgresql"])
	primary := testkit.Map(testkit.Map(postgres["primary"])["persistence"])
	if postgres["enabled"] == true && createsPersistentClaim(primary) {
		release := strings.TrimSuffix(fullname, "-registry-hub")
		volume := testkit.String(primary["volumeName"])
		if volume == "" {
			volume = "data"
		}
		expected[volume+"-"+release+"-postgresql-0"] = claimFromValues(primary, global)
	}
	return expected, nil
}

func claimFromValues(volume, global map[string]any) persistentClaim {
	class := testkit.String(global["storageClass"])
	if class == "" {
		class = testkit.String(volume["storageClass"])
	}
	if class == "" {
		class = testkit.String(volume["storageClassName"])
	}
	if class == "" {
		class = testkit.String(global["defaultStorageClass"])
	}
	return persistentClaim{Size: testkit.String(volume["size"]), StorageClass: class}
}

func createsPersistentClaim(values map[string]any) bool {
	return values["enabled"] == true && testkit.String(values["existingClaim"]) == ""
}
