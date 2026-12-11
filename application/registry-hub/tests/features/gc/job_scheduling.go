package gc

import (
	"context"
	"fmt"
	"time"

	"github.com/ben-wangz/registry-hub-tests/internal/testkit"
)

const gcStartupGrace = 90 * time.Second

type gcStartupMonitor struct {
	lastPoll time.Time
	job, uid string
	blocked  map[string]gcStartupObservation
}

type gcStartupObservation struct {
	class string
	since time.Time
}

func (m *gcStartupMonitor) check(ctx context.Context, namespace, name, jobUID string) error {
	now := time.Now()
	if name != m.job || jobUID != m.uid {
		*m = gcStartupMonitor{job: name, uid: jobUID}
	}
	if name == "" || now.Sub(m.lastPoll) < 2*time.Second {
		return nil
	}
	m.lastPoll = now
	pods, err := testkit.KubectlList(ctx, namespace, "get", "pods", "-l", "job-name="+name)
	if err != nil {
		return fmt.Errorf("environment: inspect GC Job %s Pods: %w", name, err)
	}
	return m.observe(now, pods)
}

func (m *gcStartupMonitor) observe(now time.Time, pods []testkit.Object) error {
	previous := m.blocked
	m.blocked = make(map[string]gcStartupObservation)
	for _, pod := range pods {
		if pod.UID == "" || !gcJobOwnsPod(pod.Raw, m.job, m.uid) {
			continue
		}
		reason, message := testkit.PodStartupBlock(pod.Raw, false)
		if reason == "" {
			continue
		}
		class := reason
		if reason == "ImagePullBackOff" || reason == "ErrImagePull" {
			class = "ImagePull"
		}
		observation := previous[pod.UID]
		if observation.class != class {
			observation = gcStartupObservation{class: class, since: now}
		}
		m.blocked[pod.UID] = observation
		if now.Sub(observation.since) >= gcStartupGrace {
			return fmt.Errorf("environment: GC Job %s Pod %s blocked for %s (%s): %s", m.job, pod.Name, gcStartupGrace, reason, message)
		}
	}
	return nil
}

func gcJobOwnsPod(pod map[string]any, name, uid string) bool {
	for _, raw := range testkit.Slice(testkit.Map(pod["metadata"])["ownerReferences"]) {
		owner := testkit.Map(raw)
		if owner["kind"] == "Job" && owner["name"] == name && (uid == "" || owner["uid"] == uid) {
			return true
		}
	}
	return false
}
