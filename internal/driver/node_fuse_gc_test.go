package driver

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestCollectGarbageDeletesOrphanedMounterPods(t *testing.T) {
	staging := func(name string) string {
		return "/var/lib/kubelet/plugins/kubernetes.io/csi/csi.obs.tcloudpublic.com/" + name + "/globalmount"
	}
	old := metav1.NewTime(time.Now().Add(-time.Hour))
	pod := func(stagingPath string, created metav1.Time) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name: mounterPodName("node-1", stagingPath), Namespace: "csi", CreationTimestamp: created,
				Labels:      map[string]string{mounterAppLabel: mounterAppValue, mounterDriverLabel: "csi.obs.tcloudpublic.com"},
				Annotations: map[string]string{mounterStagingAnnot: stagingPath},
			},
			Spec: corev1.PodSpec{NodeName: "node-1"},
		}
	}
	orphan, used, young, starting := pod(staging("orphan"), old), pod(staging("used"), old), pod(staging("young"), metav1.Now()), pod(staging("starting"), old)
	client := fake.NewClientset(orphan, used, young, starting)
	m := testFUSEMounter(client, &fakeMounter{})
	m.mountTable = func() ([]mountEntry, error) {
		return []mountEntry{
			{device: "0:50", mountPoint: staging("orphan")},
			{device: "0:51", mountPoint: staging("used")},
			{device: "0:51", mountPoint: "/var/lib/kubelet/pods/uid/volumes/kubernetes.io~csi/pv/mount"},
			{device: "0:52", mountPoint: staging("young")},
		}, nil
	}
	exists := func(p *corev1.Pod) bool {
		_, err := client.CoreV1().Pods("csi").Get(context.Background(), p.Name, metav1.GetOptions{})
		return err == nil
	}

	suspects := m.collectGarbage(context.Background(), map[string]bool{})
	if len(suspects) != 1 || !suspects[orphan.Name] || !exists(orphan) {
		t.Fatalf("first run: suspects %v, orphan exists %v; want the orphan suspected only", suspects, exists(orphan))
	}
	suspects = m.collectGarbage(context.Background(), suspects)
	if len(suspects) != 0 || exists(orphan) {
		t.Fatalf("second run: suspects %v, orphan exists %v; want the orphan deleted", suspects, exists(orphan))
	}
	for _, p := range []*corev1.Pod{used, young, starting} {
		if !exists(p) {
			t.Fatalf("pod for %s deleted", p.Annotations[mounterStagingAnnot])
		}
	}
}
