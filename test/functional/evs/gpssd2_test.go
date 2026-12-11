//go:build functional

package evsfunctional

import (
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"t-cloud-public-csi-driver/test/functional/framework"
)

// TestEVSGPSSD2VolumeLifecycle provisions a General Purpose SSD V2 disk with explicit IOPS and
// throughput, writes to it, expands it online and deletes it.
func TestEVSGPSSD2VolumeLifecycle(t *testing.T) {
	cfg := loadTestConfig(t)
	k := framework.NewKubectl(cfg)
	namespace := framework.TestNamespace(t)
	storageClassName := "tcloud-public-evs-func-gpssd2"
	pvcName := "evs-gpssd2-pvc"
	podName := "evs-gpssd2-pod"
	testFile := "/data/app/health.txt"
	testValue := "functional-evs-gpssd2-ok"

	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("step: collect debug output from namespace %s", namespace)
			k.CollectNamespaceDebug(t, namespace)
			collectDriverDebug(t, k)
		}
		if !cfg.KeepResources {
			t.Logf("step: delete pod %s/%s", namespace, podName)
			k.DeletePod(t, namespace, podName)
			t.Logf("step: delete pvc %s/%s", namespace, pvcName)
			k.DeletePVC(t, namespace, pvcName)
			t.Logf("step: delete namespace %s", namespace)
			k.DeleteNamespace(t, namespace)
			t.Logf("step: delete storageclass %s", storageClassName)
			k.Run(t, "delete", "storageclass", storageClassName, "--ignore-not-found=true")
		}
	})

	ensureDriverInstalled(t, cfg, k)

	t.Logf("step: create namespace %s", namespace)
	k.CreateNamespace(t, namespace)

	manifest := fmt.Sprintf(`apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: %[1]s
provisioner: csi.evs.tcloudpublic.com
allowVolumeExpansion: true
reclaimPolicy: Delete
volumeBindingMode: WaitForFirstConsumer
parameters:
  volumeType: GPSSD2
  iops: "3000"
  throughput: "125"
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: %[2]s
  namespace: %[3]s
spec:
  accessModes:
    - ReadWriteOnce
  resources:
    requests:
      storage: 10Gi
  storageClassName: %[1]s
---
apiVersion: v1
kind: Pod
metadata:
  name: %[4]s
  namespace: %[3]s
spec:
  restartPolicy: Never
  containers:
    - name: app
      image: busybox:1.36
      command:
        - sh
        - -ceu
        - |
          mkdir -p /data/app
          echo %[5]s > %[6]s
          tail -f /dev/null
      volumeMounts:
        - name: data
          mountPath: /data
  volumes:
    - name: data
      persistentVolumeClaim:
        claimName: %[2]s
`, storageClassName, pvcName, namespace, podName, testValue, testFile)

	t.Logf("step: create StorageClass %s, PVC %s/%s and pod %s/%s", storageClassName, namespace, pvcName, namespace, podName)
	k.ApplyManifest(t, manifest)

	t.Logf("step: wait for PVC %s/%s to bind", namespace, pvcName)
	k.WaitForPVCBound(t, namespace, pvcName, 5*time.Minute)
	t.Logf("step: wait for pod %s/%s to become ready", namespace, podName)
	k.WaitForPodReady(t, namespace, podName)

	output := strings.TrimSpace(k.ExecInPod(t, namespace, podName, "cat", testFile))
	if output != testValue {
		t.Fatalf("unexpected file contents in %s: got %q want %q", testFile, output, testValue)
	}

	pvName := k.GetNamespacedJSONPath(t, namespace, "pvc/"+pvcName, "{.spec.volumeName}")
	if pvName == "" {
		t.Fatal("expected bound PVC to reference a PV")
	}
	t.Logf("step: verify PV %s is a GPSSD2 disk", pvName)
	volumeType := strings.TrimSpace(k.Run(t, "get", "pv", pvName, "-o", "jsonpath={.spec.csi.volumeAttributes.volumeType}"))
	if volumeType != "GPSSD2" {
		t.Fatalf("PV %s volumeType=%q, want GPSSD2", pvName, volumeType)
	}

	t.Logf("step: expand PVC %s/%s to 20Gi", namespace, pvcName)
	k.Run(t, "-n", namespace, "patch", "pvc", pvcName, "--type=merge", "-p", `{"spec":{"resources":{"requests":{"storage":"20Gi"}}}}`)
	var capacity string
	framework.Eventually(t, 5*time.Minute, 5*time.Second, func() bool {
		capacity = k.GetNamespacedJSONPath(t, namespace, "pvc/"+pvcName, "{.status.capacity.storage}")
		return capacity == "20Gi"
	}, func() string { return fmt.Sprintf("PVC capacity is %q, want 20Gi", capacity) })

	t.Log("step: verify the file system in the pod was resized")
	var sizeKiB int
	framework.Eventually(t, 2*time.Minute, 5*time.Second, func() bool {
		fields := strings.Fields(k.ExecInPod(t, namespace, podName, "sh", "-c", "df -k /data | tail -1"))
		if len(fields) < 2 {
			return false
		}
		sizeKiB, _ = strconv.Atoi(fields[1])
		return sizeKiB > 15<<20
	}, func() string { return fmt.Sprintf("file system size is %d KiB, want more than 15 GiB", sizeKiB) })

	t.Logf("step: delete pod and PVC, wait for PV %s to be deleted", pvName)
	k.Run(t, "-n", namespace, "delete", "pod", podName, "--wait=true")
	k.Run(t, "-n", namespace, "delete", "pvc", pvcName, "--wait=true")
	k.WaitForPVDeleted(t, pvName, 5*time.Minute)
}
