package driver

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
)

const (
	mounterGCInterval = 5 * time.Minute
	// mounterGCMinAge leaves new mounter pods alone while their volume is being published.
	mounterGCMinAge  = 5 * time.Minute
	mounterGCTimeout = 3 * time.Minute
	kubeletPodsDir   = "/var/lib/kubelet/pods/"
)

// mountEntry is a mount point with the device of its file system.
type mountEntry struct {
	device     string
	mountPoint string
}

// runGC deletes orphaned mounter pods of the node every interval until ctx ends.
func (m *podFUSEMounter) runGC(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	suspects := map[string]bool{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			suspects = m.collectGarbage(ctx, suspects)
		}
	}
}

// collectGarbage deletes the mounter pods whose volume is mounted into no pod, for example
// because the volume was never unstaged. A pod is deleted only when it was already found
// orphaned by the previous run, given as suspects; it returns the orphans of this run.
func (m *podFUSEMounter) collectGarbage(ctx context.Context, suspects map[string]bool) map[string]bool {
	logger := m.logger.With("component", "fuse-mounter-gc")
	pods, err := m.client.CoreV1().Pods(m.namespace).List(ctx, metav1.ListOptions{
		LabelSelector: labels.SelectorFromSet(labels.Set{mounterAppLabel: mounterAppValue, mounterDriverLabel: m.driverName}).String(),
		FieldSelector: fields.OneTermEqualSelector("spec.nodeName", m.nodeName).String(),
	})
	if err != nil {
		logger.Warn("list mounter pods failed", "error", err)
		return suspects
	}
	mounts, err := m.mountTable()
	if err != nil {
		logger.Warn("read mount table failed", "error", err)
		return suspects
	}
	devices := map[string]string{}
	inUse := map[string]bool{}
	for _, mount := range mounts {
		devices[mount.mountPoint] = mount.device
		if strings.HasPrefix(mount.mountPoint, kubeletPodsDir) {
			inUse[mount.device] = true
		}
	}

	orphans := map[string]bool{}
	for i := range pods.Items {
		pod := &pods.Items[i]
		stagingPath := pod.Annotations[mounterStagingAnnot]
		if pod.Spec.NodeName != m.nodeName || pod.DeletionTimestamp != nil || stagingPath == "" ||
			pod.Name != mounterPodName(m.nodeName, stagingPath) || time.Since(pod.CreationTimestamp.Time) < mounterGCMinAge {
			continue
		}
		// Without a mount the client is starting, and Mount or a publish takes care of it.
		device, mounted := devices[stagingPath]
		if !mounted || inUse[device] {
			continue
		}
		if !suspects[pod.Name] {
			orphans[pod.Name] = true
			continue
		}
		logger.Info("deleting orphaned mounter pod", "pod", pod.Name, "volume_id", pod.Annotations[mounterVolumeAnnot], "staging_path", stagingPath)
		deleteCtx, cancel := context.WithTimeout(ctx, mounterGCTimeout)
		err := m.Unmount(deleteCtx, stagingPath)
		cancel()
		if err != nil {
			logger.Warn("delete orphaned mounter pod failed", "pod", pod.Name, "error", err)
			orphans[pod.Name] = true
		}
	}
	return orphans
}

// readMountTable returns the mounts visible to the node plugin.
func readMountTable() ([]mountEntry, error) {
	file, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = file.Close()
	}()

	var mounts []mountEntry
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) >= 5 {
			mounts = append(mounts, mountEntry{device: fields[2], mountPoint: fields[4]})
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read mountinfo: %w", err)
	}
	return mounts, nil
}
