//go:build functional

package obsfunctional

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"t-cloud-public-csi-driver/internal/backend"
	backendobs "t-cloud-public-csi-driver/internal/backend/obs"
	"t-cloud-public-csi-driver/test/functional/framework"
)

const (
	// The provisioner retries a refused deletion with a growing interval of up to five minutes.
	deleteTimeout = 15 * time.Minute
	// GeeseFS caches file attributes, so writes on another node may become visible late.
	visibilityTimeout = 3 * time.Minute
	// statCacheExpiry is longer than the default attribute cache time of GeeseFS (1 minute).
	statCacheExpiry = 75 * time.Second

	initialSize  = "1Gi"
	expandedSize = "2Gi"

	mounterSelector = "app.kubernetes.io/name=tcloud-public-csi-mounter,csi.tcloudpublic.com/driver=" + driverName
)

// TestOBSSharedVolumeLifecycle provisions one ReadWriteMany bucket of each type, shares it
// between two pods, expands it and mounts a prefix of it through a static PV. Deleting the PVC
// is refused while the bucket has data; the delete-data annotation lets the retried deletion
// delete the bucket. The object bucket uses the default StorageClass.
func TestOBSSharedVolumeLifecycle(t *testing.T) {
	t.Run(backendobs.BucketTypeObject, func(t *testing.T) {
		testSharedVolumeLifecycle(t, backendobs.BucketTypeObject, storageClassName)
	})
	t.Run(backendobs.BucketTypePFS, func(t *testing.T) {
		testSharedVolumeLifecycle(t, backendobs.BucketTypePFS, pfsStorageClassName)
	})
}

func testSharedVolumeLifecycle(t *testing.T, bucketType, storageClass string) {
	cfg := framework.LoadConfig(t)
	k := framework.NewKubectl(cfg)
	driver := obsDriver(t)
	service := newService(t)
	namespace := framework.TestNamespace(t)
	pvcName := "obs-pvc"
	writerPod := "obs-writer"
	readerPod := "obs-reader"
	staticPV := "obs-static-" + namespace
	staticPVC := "obs-static"
	staticPod := "obs-static-reader"
	var pvName, bucket string

	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("step: collect debug output from namespace %s", namespace)
			k.CollectNamespaceDebug(t, namespace)
			driver.CollectDebug(t, k)
		}
		if cfg.KeepResources {
			return
		}
		t.Logf("step: delete pods, PVCs, static PV, and namespace %s", namespace)
		for _, pod := range []string{writerPod, readerPod, staticPod} {
			k.DeletePod(t, namespace, pod)
		}
		k.DeletePVC(t, namespace, staticPVC)
		k.Run(t, "delete", "pv", staticPV, "--ignore-not-found=true", "--wait=false")
		if pvName != "" {
			if out, err := k.RunCommand("annotate", "pv", pvName, "--overwrite", backend.DeleteDataAnnotation(driverName)+"=true"); err != nil {
				t.Logf("annotate PV %s: %v\n%s", pvName, err, out)
			}
		}
		k.DeletePVC(t, namespace, pvcName)
		if pvName != "" {
			if out, err := k.RunCommand("wait", "--for=delete", "pv/"+pvName, "--timeout="+deleteTimeout.String()); err != nil {
				t.Errorf("PV %s was not deleted: %v\n%s", pvName, err, out)
			}
		}
		k.DeleteNamespace(t, namespace)
		if storageClass != storageClassName {
			k.Run(t, "delete", "storageclass", storageClass, "--ignore-not-found=true")
		}
	})

	ensureDriverInstalled(t, cfg, k)
	if storageClass != storageClassName {
		t.Logf("step: create StorageClass %s with bucketType %s", storageClass, bucketType)
		k.ApplyManifest(t, storageClassManifest(storageClass, bucketType))
	}

	t.Logf("step: create namespace %s", namespace)
	k.CreateNamespace(t, namespace)

	t.Logf("step: create RWX PVC %s/%s (%s) and pods %s, %s", namespace, pvcName, initialSize, writerPod, readerPod)
	k.ApplyManifest(t, pvcManifest(namespace, pvcName, "ReadWriteMany", storageClass, "")+podManifest(namespace, writerPod, pvcName, false)+podManifest(namespace, readerPod, pvcName, false))
	k.WaitForPVCBound(t, namespace, pvcName, 5*time.Minute)
	pvName = k.GetNamespacedJSONPath(t, namespace, "pvc/"+pvcName, "{.spec.volumeName}")
	if pvName == "" {
		t.Fatal("expected bound PVC to reference a PV")
	}
	bucket = strings.TrimSpace(k.Run(t, "get", "pv", pvName, "-o", "jsonpath={.spec.csi.volumeHandle}"))

	t.Logf("step: verify PV %s volume attributes and bucket %s", pvName, bucket)
	attrs := k.Run(t, "get", "pv", pvName, "-o", "jsonpath={.spec.csi.volumeAttributes}")
	framework.MustContain(t, "PV volume attributes", attrs, `"bucketType":"`+bucketType+`"`)
	vol, err := service.GetVolume(testContext(t), bucket)
	if err != nil {
		t.Fatalf("get bucket %s: %v", bucket, err)
	}
	if vol.VolumeType != bucketType || vol.SizeBytes != gib {
		t.Fatalf("bucket %s has type %q and quota %d, want %q and %d", bucket, vol.VolumeType, vol.SizeBytes, bucketType, gib)
	}

	k.WaitForPodReady(t, namespace, writerPod)
	k.WaitForPodReady(t, namespace, readerPod)
	if pods := mounterPods(t, k); len(pods) == 0 {
		t.Fatalf("no mounter pods in namespace %s", driverNamespace)
	}

	t.Log("step: verify both pods see each other's writes")
	writerValue := "written-by-" + writerPod
	k.ExecInPod(t, namespace, writerPod, "sh", "-c", "mkdir -p /data/dir/sub && echo "+writerValue+" > /data/from-writer.txt && echo "+writerValue+" > /data/dir/sub/static.txt")
	waitForFileContent(t, k, namespace, readerPod, "/data/from-writer.txt", writerValue)
	readerValue := "written-by-" + readerPod
	k.ExecInPod(t, namespace, readerPod, "sh", "-c", "echo "+readerValue+" > /data/from-reader.txt")
	waitForFileContent(t, k, namespace, writerPod, "/data/from-reader.txt", readerValue)

	t.Logf("step: wait %s for the attribute cache to expire and verify nested files stay files", statCacheExpiry)
	time.Sleep(statCacheExpiry)
	for _, pod := range []string{writerPod, readerPod} {
		out, err := k.RunCommand("-n", namespace, "exec", pod, "--", "sh", "-c", "test -f /data/dir/sub/static.txt && cat /data/dir/sub/static.txt")
		if err != nil || strings.TrimSpace(out) != writerValue {
			t.Fatalf("pod %s/%s reads %q from /data/dir/sub/static.txt after the cache expired, want %q: %v", namespace, pod, strings.TrimSpace(out), writerValue, err)
		}
	}

	t.Logf("step: verify no VolumeAttachment exists for PV %s", pvName)
	attachments := strings.TrimSpace(k.Run(t, "get", "volumeattachment", "-o", `jsonpath={range .items[?(@.spec.source.persistentVolumeName=="`+pvName+`")]}{.metadata.name}{"\n"}{end}`))
	if attachments != "" {
		t.Fatalf("unexpected VolumeAttachments for PV %s: %s", pvName, attachments)
	}

	t.Logf("step: expand PVC %s/%s to %s", namespace, pvcName, expandedSize)
	k.Run(t, "-n", namespace, "patch", "pvc", pvcName, "--type=merge", "-p", fmt.Sprintf(`{"spec":{"resources":{"requests":{"storage":%q}}}}`, expandedSize))
	var capacity string
	framework.Eventually(t, 5*time.Minute, 5*time.Second, func() bool {
		capacity = k.GetNamespacedJSONPath(t, namespace, "pvc/"+pvcName, "{.status.capacity.storage}")
		return capacity == expandedSize
	}, func() string {
		return fmt.Sprintf("PVC %s/%s capacity is %q, want %s", namespace, pvcName, capacity, expandedSize)
	})
	usage, err := service.VolumeUsage(testContext(t), bucket)
	if err != nil {
		t.Fatalf("usage of bucket %s: %v", bucket, err)
	}
	if usage.TotalBytes != 2*gib {
		t.Fatalf("bucket %s quota is %d after expand, want %d", bucket, usage.TotalBytes, 2*gib)
	}

	t.Logf("step: mount prefix dir/sub of bucket %s read-only through static PV %s", bucket, staticPV)
	k.ApplyManifest(t, staticPVManifest(staticPV, bucket+":dir/sub", namespace, staticPVC)+pvcManifest(namespace, staticPVC, "ReadOnlyMany", "", staticPV)+podManifest(namespace, staticPod, staticPVC, true))
	k.WaitForPodReady(t, namespace, staticPod)
	waitForFileContent(t, k, namespace, staticPod, "/data/static.txt", writerValue)
	if out, err := k.RunCommand("-n", namespace, "exec", staticPod, "--", "sh", "-c", "echo x > /data/denied.txt"); err == nil {
		t.Fatalf("write to the read-only static volume succeeded:\n%s", out)
	}

	t.Log("step: delete the static PV and keep the bucket")
	k.DeletePod(t, namespace, staticPod)
	k.WaitForPodDeleted(t, namespace, staticPod)
	k.DeletePVC(t, namespace, staticPVC)
	k.Run(t, "delete", "pv", staticPV, "--wait=true", "--timeout=2m")
	if _, err := service.GetVolume(testContext(t), bucket); err != nil {
		t.Fatalf("bucket %s after deleting the static PV: %v", bucket, err)
	}

	t.Log("step: delete the mounter pod and verify a new pod of the still staged volume gets a FUSE client")
	mounter := strings.TrimSpace(k.Run(t, "-n", driverNamespace, "get", "pods", "-l", mounterSelector,
		"-o", `jsonpath={.items[?(@.metadata.annotations.csi\.tcloudpublic\.com/volume-id=="`+bucket+`")].metadata.name}`))
	if mounter == "" || strings.Contains(mounter, " ") {
		t.Fatalf("mounter pods of PV %s = %q, want one", pvName, mounter)
	}
	k.DeletePod(t, driverNamespace, mounter)
	k.WaitForPodDeleted(t, driverNamespace, mounter)
	k.DeletePod(t, namespace, readerPod)
	k.WaitForPodDeleted(t, namespace, readerPod)
	k.ApplyManifest(t, podManifest(namespace, readerPod, pvcName, false))
	k.WaitForPodReady(t, namespace, readerPod)
	waitForFileContent(t, k, namespace, readerPod, "/data/from-writer.txt", writerValue)

	t.Log("step: delete pods and verify the mounter pods are deleted")
	k.DeletePod(t, namespace, writerPod)
	k.DeletePod(t, namespace, readerPod)
	k.WaitForPodDeleted(t, namespace, writerPod)
	k.WaitForPodDeleted(t, namespace, readerPod)
	var pods []string
	framework.Eventually(t, 3*time.Minute, 5*time.Second, func() bool {
		pods = mounterPods(t, k)
		return len(pods) == 0
	}, func() string {
		return fmt.Sprintf("mounter pods are left: %v", pods)
	})

	t.Logf("step: delete PVC while bucket %s has data and verify the deletion of PV %s is refused", bucket, pvName)
	k.DeletePVC(t, namespace, pvcName)
	var events string
	framework.Eventually(t, 5*time.Minute, 10*time.Second, func() bool {
		events, _ = k.RunCommand("get", "events", "-A", "--field-selector", "involvedObject.name="+pvName, "-o", "jsonpath={range .items[*]}{.reason}: {.message}{\"\\n\"}{end}")
		return strings.Contains(events, "VolumeFailedDelete") && strings.Contains(events, "not empty")
	}, func() string {
		return fmt.Sprintf("no refused deletion reported for PV %s:\n%s", pvName, events)
	})
	if _, err := service.GetVolume(testContext(t), bucket); err != nil {
		t.Fatalf("non-empty bucket %s after the refused deletion: %v", bucket, err)
	}

	t.Logf("step: annotate PV %s to delete the data and wait for the retried deletion", pvName)
	k.Run(t, "annotate", "pv", pvName, "--overwrite", backend.DeleteDataAnnotation(driverName)+"=true")
	k.WaitForPVDeleted(t, pvName, deleteTimeout)
	if _, err := service.GetVolume(testContext(t), bucket); !errors.Is(err, backend.ErrVolumeNotFound) {
		t.Fatalf("bucket %s after PV %s was deleted: %v, want not found", bucket, pvName, err)
	}

	t.Logf("OBS lifecycle succeeded with PV %s", pvName)
	pvName = ""
}

func mounterPods(t *testing.T, k *framework.Kubectl) []string {
	t.Helper()

	return strings.Fields(k.Run(t, "-n", driverNamespace, "get", "pods", "-l", mounterSelector, "-o", "jsonpath={.items[*].metadata.name}"))
}

func waitForFileContent(t *testing.T, k *framework.Kubectl, namespace, pod, path, want string) {
	t.Helper()

	var got string
	framework.Eventually(t, visibilityTimeout, 5*time.Second, func() bool {
		out, err := k.RunCommand("-n", namespace, "exec", pod, "--", "cat", path)
		got = strings.TrimSpace(out)
		return err == nil && got == want
	}, func() string {
		return fmt.Sprintf("pod %s/%s reads %q from %s, want %q", namespace, pod, got, path, want)
	})
}

func pvcManifest(namespace, name, accessMode, storageClass, volumeName string) string {
	manifest := fmt.Sprintf(`---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: %s
  namespace: %s
spec:
  accessModes:
    - %s
  resources:
    requests:
      storage: %s
  storageClassName: %q
`, name, namespace, accessMode, initialSize, storageClass)
	if volumeName != "" {
		manifest += "  volumeName: " + volumeName + "\n"
	}
	return manifest
}

func podManifest(namespace, name, pvcName string, readOnly bool) string {
	return fmt.Sprintf(`---
apiVersion: v1
kind: Pod
metadata:
  name: %s
  namespace: %s
spec:
  restartPolicy: Never
  containers:
    - name: app
      image: busybox:1.36
      command: ["sh", "-c", "tail -f /dev/null"]
      volumeMounts:
        - name: data
          mountPath: /data
  volumes:
    - name: data
      persistentVolumeClaim:
        claimName: %s
        readOnly: %t
`, name, namespace, pvcName, readOnly)
}

func storageClassManifest(name, bucketType string) string {
	return fmt.Sprintf(`---
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: %s
provisioner: %s
allowVolumeExpansion: true
reclaimPolicy: Delete
volumeBindingMode: Immediate
parameters:
  bucketType: %s
`, name, driverName, bucketType)
}

func staticPVManifest(name, volumeHandle, claimNamespace, claimName string) string {
	return fmt.Sprintf(`---
apiVersion: v1
kind: PersistentVolume
metadata:
  name: %s
spec:
  accessModes:
    - ReadOnlyMany
  capacity:
    storage: %s
  persistentVolumeReclaimPolicy: Retain
  storageClassName: ""
  claimRef:
    namespace: %s
    name: %s
  csi:
    driver: %s
    volumeHandle: %s
`, name, initialSize, claimNamespace, claimName, driverName, volumeHandle)
}
