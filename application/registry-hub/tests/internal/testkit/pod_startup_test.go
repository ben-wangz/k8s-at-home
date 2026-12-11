package testkit

import "testing"

func TestPodStartupBlock(t *testing.T) {
	type fields = map[string]any
	for _, tc := range []struct {
		phase, waiting string
		creating       bool
		want           string
	}{
		{"Pending", "", true, "Pending"}, {"Pending", "", false, ""},
		{"Pending", "ContainerCreating", true, "ContainerCreating"}, {"Pending", "ContainerCreating", false, ""},
		{"Pending", "ImagePullBackOff", false, "ImagePullBackOff"}, {"Pending", "ErrImagePull", true, "ErrImagePull"},
		{"Failed", "ImagePullBackOff", true, ""}, {"Running", "CrashLoopBackOff", true, ""},
	} {
		status := fields{"phase": tc.phase, "containerStatuses": []any{fields{"state": fields{"waiting": fields{"reason": tc.waiting}}}}}
		got, _ := PodStartupBlock(fields{"status": status}, tc.creating)
		if got != tc.want {
			t.Errorf("%+v: got %q", tc, got)
		}
	}
}
