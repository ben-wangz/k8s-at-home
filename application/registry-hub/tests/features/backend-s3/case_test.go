package backends3

import "testing"

func TestCompareObjectSnapshotsAllowsWholeReclaimableCacheIdentity(t *testing.T) {
	dataKey := backendS3Prefix + "/cache/objects/blob/data"
	prefix := backendS3Prefix + "/cache/objects/blob/"
	before := map[string]string{
		dataKey:                 "data:10",
		prefix + "staging/part": "part:20",
		backendS3Prefix + "/cache/objects/other/data": "body:50",
	}
	after := map[string]string{backendS3Prefix + "/cache/objects/other/data": "body:50"}
	if err := compareObjectSnapshots(before, after, dataKey); err != nil {
		t.Fatalf("compareObjectSnapshots accepted whole cache identity reclamation: %v", err)
	}

	partial := map[string]string{
		prefix + "staging/part":                       "part:20",
		backendS3Prefix + "/cache/objects/other/data": "body:50",
	}
	if err := compareObjectSnapshots(before, partial, dataKey); err == nil {
		t.Fatal("compareObjectSnapshots accepted partial cache identity reclamation")
	}
}

func TestPayloadSnapshotRejectsStateObjects(t *testing.T) {
	objects := map[string]string{
		backendS3Prefix + "/system/state-database-binding":                   "binding:64",
		backendS3Prefix + "/cache/objects/blob/data":                         "blob:10",
		backendS3Prefix + "/downloads/v1/transfer/sessions/session/chunks/0": "chunk:10",
	}
	if err := verifyPayloadObjects(objects); err != nil {
		t.Fatal(err)
	}
	objects[backendS3Prefix+"/tasks/state/task.json"] = "task:10"
	if err := verifyPayloadObjects(objects); err == nil {
		t.Fatal("S3 accepted a state object")
	}
}
