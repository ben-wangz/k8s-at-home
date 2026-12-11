package testkit

// PodStartupBlock reports scheduling and container startup conditions, excluding terminal Pods.
func PodStartupBlock(pod map[string]any, includeCreating bool) (reason, message string) {
	status := Map(pod["status"])
	phase := String(status["phase"])
	if phase == "Succeeded" || phase == "Failed" {
		return "", ""
	}
	for _, raw := range Slice(status["conditions"]) {
		c := Map(raw)
		if phase == "Pending" && c["type"] == "PodScheduled" && c["status"] == "False" && c["reason"] == "Unschedulable" {
			return "Unschedulable", String(c["message"])
		}
	}
	for _, key := range []string{"initContainerStatuses", "containerStatuses"} {
		for _, c := range Slice(status[key]) {
			w := Map(Map(Map(c)["state"])["waiting"])
			reason := String(w["reason"])
			if reason == "ErrImagePull" || reason == "ImagePullBackOff" || includeCreating && reason == "ContainerCreating" {
				return reason, String(w["message"])
			}
		}
	}
	if includeCreating && phase == "Pending" {
		return "Pending", String(status["message"])
	}
	return "", ""
}
