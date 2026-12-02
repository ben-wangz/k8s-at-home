package gc

import "testing"

func TestBlobTaskCompletionRequiresTerminalProtectionCleanup(t *testing.T) {
	cases := []struct {
		name string
		task map[string]any
		want bool
	}{
		{
			name: "cleanup complete",
			task: map[string]any{"status": "solidified", "terminalCleanupComplete": true, "gcProtectionActive": false},
			want: true,
		},
		{
			name: "cleanup pending",
			task: map[string]any{"status": "solidified", "gcProtected": true, "gcProtectionActive": true},
		},
		{
			name: "cleanup flag missing",
			task: map[string]any{"status": "solidified", "gcProtectionActive": false},
		},
		{
			name: "verified local",
			task: map[string]any{"status": "verified_local", "terminalCleanupComplete": true, "gcProtectionActive": false},
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if got := blobTaskIsSolidified(test.task); got != test.want {
				t.Fatalf("blobTaskIsSolidified() = %t, want %t", got, test.want)
			}
		})
	}
}
