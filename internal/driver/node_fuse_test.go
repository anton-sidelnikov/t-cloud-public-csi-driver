package driver

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"t-cloud-public-csi-driver/internal/backend"
	backendobs "t-cloud-public-csi-driver/internal/backend/obs"
)

const testStagingPath = "/var/lib/kubelet/plugins/kubernetes.io/csi/csi.obs.tcloudpublic.com/abc/globalmount"

func testFUSEMounter(client *fake.Clientset, mounter *fakeMounter) *podFUSEMounter {
	return &podFUSEMounter{
		client:     client,
		mounter:    mounter,
		driverName: "csi.obs.tcloudpublic.com",
		namespace:  "csi",
		image:      "driver:1",
		secret:     "cloud",
		nodeName:   "node-1",
		timeout:    200 * time.Millisecond,
		poll:       10 * time.Millisecond,
		logger:     slog.New(slog.DiscardHandler),
	}
}

var testFUSEMount = backend.FUSEMount{
	Command:   []string{"geesefs", "-f", "bucket"},
	FSType:    "fuse.geesefs",
	SecretEnv: []backend.SecretEnv{{Name: "AWS_ACCESS_KEY_ID", Key: "OS_ACCESS_KEY"}, {Name: "AWS_SESSION_TOKEN", Key: "OS_SECURITY_TOKEN", Optional: true}},
}

func TestPodFUSEMounterCreatesPodAndWaitsForMount(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1", UID: "uid-1"}}
	client := fake.NewClientset(node)
	mounter := &fakeMounter{mounted: map[string]bool{testStagingPath: true}}
	m := testFUSEMounter(client, mounter)
	// A mount without pod is stale; the fake stays mounted, standing in for the new client.
	if err := m.Mount(context.Background(), "bucket", testStagingPath, testFUSEMount); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(mounter.unmountCalls, []string{testStagingPath}) {
		t.Fatalf("stale mount not unmounted: %v", mounter.unmountCalls)
	}

	pod, err := client.CoreV1().Pods("csi").Get(context.Background(), mounterPodName("node-1", testStagingPath), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	spec := pod.Spec
	container := spec.Containers[0]
	parent := strings.TrimSuffix(testStagingPath, "/globalmount")
	switch {
	case spec.NodeName != "node-1", !spec.HostNetwork, *spec.AutomountServiceAccountToken:
		t.Fatalf("unexpected pod spec %+v", spec)
	case container.Image != "driver:1" || !*container.SecurityContext.Privileged:
		t.Fatalf("unexpected container %+v", container)
	case spec.Volumes[0].HostPath.Path != parent || container.VolumeMounts[0].MountPath != parent ||
		*container.VolumeMounts[0].MountPropagation != corev1.MountPropagationBidirectional:
		t.Fatalf("unexpected staging volume %+v %+v", spec.Volumes, container.VolumeMounts)
	case !slices.Equal(container.Command[len(container.Command)-3:], testFUSEMount.Command):
		t.Fatalf("unexpected command %q", container.Command)
	case len(pod.OwnerReferences) != 1 || pod.OwnerReferences[0].UID != "uid-1":
		t.Fatalf("unexpected owner %+v", pod.OwnerReferences)
	}
	env := map[string]corev1.EnvVar{}
	for _, e := range container.Env {
		env[e.Name] = e
	}
	if env[mounterMountPointEnv].Value != testStagingPath {
		t.Fatalf("mount point env = %+v", env[mounterMountPointEnv])
	}
	if ref := env["AWS_SESSION_TOKEN"].ValueFrom.SecretKeyRef; ref.Name != "cloud" || ref.Key != "OS_SECURITY_TOKEN" || !*ref.Optional {
		t.Fatalf("token env = %+v", ref)
	}
	if ref := env["AWS_ACCESS_KEY_ID"].ValueFrom.SecretKeyRef; *ref.Optional {
		t.Fatalf("access key env is optional")
	}
}

func TestPodFUSEMounterUsesOwnImage(t *testing.T) {
	plugin := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "node-plugin", Namespace: "csi"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "liveness-probe", Image: "probe:1"}, {Name: driverContainerName, Image: "driver:2"}}},
	}
	client := fake.NewClientset(plugin)
	m := testFUSEMounter(client, &fakeMounter{mounted: map[string]bool{testStagingPath: true}})
	m.image, m.podName = "", "node-plugin"
	if err := m.Mount(context.Background(), "bucket", testStagingPath, testFUSEMount); err != nil {
		t.Fatal(err)
	}
	pod, err := client.CoreV1().Pods("csi").Get(context.Background(), mounterPodName("node-1", testStagingPath), metav1.GetOptions{})
	if err != nil || pod.Spec.Containers[0].Image != "driver:2" {
		t.Fatalf("mounter pod = %v, %v", pod, err)
	}
}

func TestPodFUSEMounterTimeoutReportsPodProblem(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: mounterPodName("node-1", testStagingPath), Namespace: "csi"},
		Status: corev1.PodStatus{Phase: corev1.PodPending, ContainerStatuses: []corev1.ContainerStatus{{
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CreateContainerConfigError", Message: `secret "cloud" not found`}},
		}}},
	}
	m := testFUSEMounter(fake.NewClientset(pod), &fakeMounter{})
	err := m.Mount(context.Background(), "bucket", testStagingPath, testFUSEMount)
	if err == nil || !strings.Contains(err.Error(), "timed out") || !strings.Contains(err.Error(), `secret "cloud" not found`) {
		t.Fatalf("error = %v", err)
	}
}

func TestPodFUSEMounterDeletesFinishedPod(t *testing.T) {
	name := mounterPodName("node-1", testStagingPath)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "csi"},
		Status:     corev1.PodStatus{Phase: corev1.PodFailed},
	}
	client := fake.NewClientset(pod)
	m := testFUSEMounter(client, &fakeMounter{})
	if err := m.Mount(context.Background(), "bucket", testStagingPath, testFUSEMount); err == nil {
		t.Fatal("finished pod reported as mounted")
	}
	if _, err := client.CoreV1().Pods("csi").Get(context.Background(), name, metav1.GetOptions{}); err == nil {
		t.Fatal("finished pod not deleted")
	}
}

func TestPodFUSEMounterUnmountDeletesPod(t *testing.T) {
	name := mounterPodName("node-1", testStagingPath)
	client := fake.NewClientset(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "csi"}})
	m := testFUSEMounter(client, &fakeMounter{})
	if err := m.Unmount(context.Background(), testStagingPath); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CoreV1().Pods("csi").Get(context.Background(), name, metav1.GetOptions{}); err == nil {
		t.Fatal("pod not deleted")
	}
	if err := m.Unmount(context.Background(), testStagingPath); err != nil {
		t.Fatalf("second unmount: %v", err)
	}
}

type fakeUsageGetter struct {
	usage backend.VolumeUsage
	err   error
}

func (f fakeUsageGetter) VolumeUsage(context.Context, string) (backend.VolumeUsage, error) {
	return f.usage, f.err
}

func TestNodeGetVolumeStatsUsesCloudUsage(t *testing.T) {
	server := newShareNodeServer(&fakeMounter{}, &fakeDeviceManager{})
	dir := t.TempDir()
	req := &csi.NodeGetVolumeStatsRequest{VolumeId: "bucket", VolumePath: dir}

	server.usageGetter = fakeUsageGetter{usage: backend.VolumeUsage{TotalBytes: 100, UsedBytes: 30, Objects: 7}}
	resp, err := server.NodeGetVolumeStats(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	want := []*csi.VolumeUsage{
		{Unit: csi.VolumeUsage_BYTES, Total: 100, Available: 70, Used: 30},
		{Unit: csi.VolumeUsage_INODES, Used: 7},
	}
	for i := range want {
		if !proto.Equal(resp.GetUsage()[i], want[i]) {
			t.Fatalf("usage[%d] = %v, want %v", i, resp.GetUsage()[i], want[i])
		}
	}

	server.usageGetter = fakeUsageGetter{usage: backend.VolumeUsage{UsedBytes: 30}}
	if resp, err := server.NodeGetVolumeStats(context.Background(), req); err != nil || resp.GetUsage()[0].GetTotal() != 0 || resp.GetUsage()[0].GetUsed() != 30 {
		t.Fatalf("usage without quota = %v, %v", resp.GetUsage(), err)
	}

	server.usageGetter = fakeUsageGetter{err: backend.ErrVolumeNotFound}
	_, err = server.NodeGetVolumeStats(context.Background(), req)
	assertCode(t, err, codes.NotFound)

	_, err = server.NodeGetVolumeStats(context.Background(), &csi.NodeGetVolumeStatsRequest{VolumeId: "bucket", VolumePath: dir + "/missing"})
	assertCode(t, err, codes.NotFound)
}

type recordingFUSEMounter struct {
	mounts []backend.FUSEMount
}

func (r *recordingFUSEMounter) Mount(_ context.Context, _, _ string, mount backend.FUSEMount) error {
	r.mounts = append(r.mounts, mount)
	return nil
}

func (r *recordingFUSEMounter) Unmount(context.Context, string) error { return nil }

func TestNodeStageVolumeLooksUpBucketType(t *testing.T) {
	fuse := &recordingFUSEMounter{}
	server := newShareNodeServer(&fakeMounter{}, &fakeDeviceManager{})
	server.driver = backendobs.New("eu-de", "", false)
	server.fuse = fuse
	server.volumeGetter = &listingShareService{volumes: []*backend.Volume{{ID: "static-bucket:app", Name: "static-bucket", VolumeType: backendobs.BucketTypePFS}}}
	capability := &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
	}

	for _, volumeID := range []string{"static-bucket:app", "missing-bucket"} {
		_, err := server.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{
			VolumeId: volumeID, StagingTargetPath: testStagingPath, VolumeCapability: capability,
		})
		if volumeID == "missing-bucket" {
			assertCode(t, err, codes.NotFound)
			continue
		}
		if err != nil {
			t.Fatalf("NodeStageVolume: %v", err)
		}
	}
	if len(fuse.mounts) != 1 || !slices.Contains(fuse.mounts[0].Command, "--no-dir-object") {
		t.Fatalf("mounts = %+v, want one PFS mount", fuse.mounts)
	}
}

func TestNodePublishVolumeStartsFUSEClient(t *testing.T) {
	fuse := &recordingFUSEMounter{}
	mounter := &fakeMounter{}
	server := newShareNodeServer(mounter, &fakeDeviceManager{})
	server.driver = backendobs.New("eu-de", "", false)
	server.fuse = fuse
	target := "/var/lib/kubelet/pods/uid/volumes/kubernetes.io~csi/pv/mount"

	_, err := server.NodePublishVolume(context.Background(), &csi.NodePublishVolumeRequest{
		VolumeId: "my-bucket", StagingTargetPath: testStagingPath, TargetPath: target,
		VolumeContext: map[string]string{"bucketType": backendobs.BucketTypeObject},
		VolumeCapability: &csi.VolumeCapability{
			AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER},
		},
	})
	if err != nil {
		t.Fatalf("NodePublishVolume: %v", err)
	}
	if len(fuse.mounts) != 1 {
		t.Fatalf("mounts = %+v, want the FUSE client started", fuse.mounts)
	}
	if len(mounter.mountCalls) != 1 || mounter.mountCalls[0].source != testStagingPath || mounter.mountCalls[0].target != target {
		t.Fatalf("mount calls = %+v, want a bind mount of the staging path", mounter.mountCalls)
	}
}
