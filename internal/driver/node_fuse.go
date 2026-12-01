package driver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"t-cloud-public-csi-driver/internal/backend"
	"t-cloud-public-csi-driver/internal/config"
)

const (
	mounterPodPrefix      = "tcloud-public-csi-mounter-"
	mounterContainer      = "mounter"
	mounterAppLabel       = "app.kubernetes.io/name"
	mounterAppValue       = "tcloud-public-csi-mounter"
	mounterDriverLabel    = "csi.tcloudpublic.com/driver"
	mounterVolumeAnnot    = "csi.tcloudpublic.com/volume-id"
	mounterStagingAnnot   = "csi.tcloudpublic.com/staging-path"
	mounterMountPointEnv  = "MOUNT_POINT"
	mounterGracePeriod    = 60
	driverContainerName   = "tcloud-public-csi-driver"
	defaultMounterTimeout = time.Minute
	defaultMounterPoll    = 500 * time.Millisecond
)

// fuseMounter runs FUSE clients for staged volumes.
type fuseMounter interface {
	// Mount starts the client of a volume at stagingPath and waits for the mount.
	Mount(ctx context.Context, volumeID, stagingPath string, mount backend.FUSEMount) error
	// Unmount stops the client of stagingPath and waits until it is gone.
	Unmount(ctx context.Context, stagingPath string) error
}

// podFUSEMounter runs every FUSE client in its own pod on the node, so that mounts survive
// restarts and upgrades of the node plugin. The pod mounts the parent directory of the
// staging path with bidirectional propagation and the client mounts the staging path.
type podFUSEMounter struct {
	client     kubernetes.Interface
	mounter    nodeMounter
	driverName string
	namespace  string
	podName    string
	imageMu    sync.Mutex
	image      string
	secret     string
	nodeName   string
	timeout    time.Duration
	poll       time.Duration
	logger     *slog.Logger
	mountTable func() ([]mountEntry, error)
}

func newPodFUSEMounter(cfg config.Config, mounter nodeMounter) (*podFUSEMounter, error) {
	client, err := newInClusterKubeClient()
	if err != nil {
		return nil, fmt.Errorf("create kubernetes client: %w", err)
	}
	return &podFUSEMounter{
		client:     client,
		mounter:    mounter,
		driverName: cfg.DriverName,
		namespace:  cfg.Namespace,
		image:      cfg.MounterImage,
		podName:    cfg.PodName,
		secret:     cfg.MounterSecret,
		nodeName:   cfg.NodeID,
		timeout:    defaultMounterTimeout,
		poll:       defaultMounterPoll,
		logger:     slog.Default().With("component", "fuse-mounter", "node", cfg.NodeID),
		mountTable: readMountTable,
	}, nil
}

// mounterPodName is unique per node and staging path.
func mounterPodName(nodeName, stagingPath string) string {
	sum := sha256.Sum256([]byte(nodeName + "\x00" + stagingPath))
	return mounterPodPrefix + hex.EncodeToString(sum[:])[:20]
}

// mounterImage returns the configured image or else the image of the node plugin itself.
func (m *podFUSEMounter) mounterImage(ctx context.Context) (string, error) {
	m.imageMu.Lock()
	defer m.imageMu.Unlock()
	if m.image != "" {
		return m.image, nil
	}
	pod, err := m.client.CoreV1().Pods(m.namespace).Get(ctx, m.podName, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("get node plugin pod %s for the mounter image: %w", m.podName, err)
	}
	for _, container := range pod.Spec.Containers {
		if container.Name == driverContainerName && container.Image != "" {
			m.image = container.Image
			return m.image, nil
		}
	}
	return "", fmt.Errorf("node plugin pod %s has no container %s, set CSI_MOUNTER_IMAGE", m.podName, driverContainerName)
}

func (m *podFUSEMounter) Mount(ctx context.Context, volumeID, stagingPath string, mount backend.FUSEMount) error {
	name := mounterPodName(m.nodeName, stagingPath)
	logger := m.logger.With("volume_id", volumeID, "pod", name, "staging_path", stagingPath)
	pods := m.client.CoreV1().Pods(m.namespace)

	pod, err := pods.Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		// A mount without a client is stale, for example after the pod was deleted.
		if mounted, err := m.mounter.IsMounted(stagingPath); err != nil {
			return fmt.Errorf("check staging mount: %w", err)
		} else if mounted {
			logger.Warn("unmounting a staging path without mounter pod")
			if err := m.mounter.Unmount(ctx, stagingPath); err != nil {
				return fmt.Errorf("unmount stale staging mount: %w", err)
			}
		}
		image, err := m.mounterImage(ctx)
		if err != nil {
			return err
		}
		pod = m.mounterPod(ctx, name, image, volumeID, stagingPath, mount)
		logger.Info("creating mounter pod", "image", image)
		if _, err := pods.Create(ctx, pod, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create mounter pod %s: %w", name, err)
		}
	case err != nil:
		return fmt.Errorf("get mounter pod %s: %w", name, err)
	case pod.DeletionTimestamp != nil:
		return fmt.Errorf("mounter pod %s is terminating, retry later", name)
	case pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded:
		logger.Warn("deleting finished mounter pod", "phase", pod.Status.Phase)
		if err := pods.Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete finished mounter pod %s: %w", name, err)
		}
		return fmt.Errorf("mounter pod %s finished (%s): %s, retry later", name, pod.Status.Phase, podProblem(pod))
	}

	return m.waitFor(ctx, func(ctx context.Context) (bool, error) {
		mounted, err := m.mounter.IsMounted(stagingPath)
		if err != nil || mounted {
			return mounted, err
		}
		return false, nil
	}, func(ctx context.Context) string {
		pod, err := pods.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err.Error()
		}
		return podProblem(pod)
	}, fmt.Sprintf("mounter pod %s to mount %s", name, stagingPath))
}

func (m *podFUSEMounter) Unmount(ctx context.Context, stagingPath string) error {
	name := mounterPodName(m.nodeName, stagingPath)
	pods := m.client.CoreV1().Pods(m.namespace)
	err := pods.Delete(ctx, name, metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("delete mounter pod %s: %w", name, err)
	}
	m.logger.Info("deleted mounter pod", "pod", name, "staging_path", stagingPath)
	// The client unmounts on SIGTERM; the pod is gone once it has flushed its data.
	return m.waitFor(ctx, func(ctx context.Context) (bool, error) {
		_, err := pods.Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	}, nil, fmt.Sprintf("mounter pod %s to terminate", name))
}

// waitFor polls done until it reports true, the timeout expires or ctx ends; problem
// describes the state for the timeout error.
func (m *podFUSEMounter) waitFor(ctx context.Context, done func(context.Context) (bool, error), problem func(context.Context) string, what string) error {
	timeout := m.timeout
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < timeout {
		timeout = time.Until(deadline)
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(m.poll)
	defer ticker.Stop()
	for {
		ok, err := done(waitCtx)
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		if ok {
			return nil
		}
		select {
		case <-waitCtx.Done():
			msg := fmt.Sprintf("timed out waiting for %s", what)
			if problem != nil {
				// waitCtx has expired, so the state is read with the parent context.
				if detail := problem(context.WithoutCancel(ctx)); detail != "" {
					msg += ": " + detail
				}
			}
			return errors.New(msg)
		case <-ticker.C:
		}
	}
}

// podProblem summarizes why a mounter pod is not mounting.
func podProblem(pod *corev1.Pod) string {
	for _, status := range pod.Status.ContainerStatuses {
		if waiting := status.State.Waiting; waiting != nil && waiting.Reason != "" {
			detail := waiting.Reason
			if waiting.Message != "" {
				detail += ": " + waiting.Message
			}
			if last := status.LastTerminationState.Terminated; last != nil && last.Message != "" {
				detail += "; last exit: " + strings.TrimSpace(last.Message)
			}
			return detail
		}
		if terminated := status.State.Terminated; terminated != nil {
			return fmt.Sprintf("%s (exit code %d): %s", terminated.Reason, terminated.ExitCode, strings.TrimSpace(terminated.Message))
		}
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Status != corev1.ConditionTrue && condition.Message != "" {
			return condition.Message
		}
	}
	return "pod phase " + string(pod.Status.Phase)
}

func (m *podFUSEMounter) mounterPod(ctx context.Context, name, image, volumeID, stagingPath string, mount backend.FUSEMount) *corev1.Pod {
	privileged := true
	bidirectional := corev1.MountPropagationBidirectional
	hostPathDirectory := corev1.HostPathDirectory
	automount := false
	grace := int64(mounterGracePeriod)
	parent := filepath.Dir(stagingPath)

	env := []corev1.EnvVar{{Name: mounterMountPointEnv, Value: stagingPath}}
	for _, secretEnv := range mount.SecretEnv {
		optional := secretEnv.Optional
		env = append(env, corev1.EnvVar{Name: secretEnv.Name, ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: m.secret},
				Key:                  secretEnv.Key,
				Optional:             &optional,
			},
		}})
	}
	// A restarted client first removes the mount of its predecessor.
	command := append([]string{"/bin/sh", "-c", `umount -l "$` + mounterMountPointEnv + `" 2>/dev/null; exec "$@" "$` + mounterMountPointEnv + `"`, "mounter"}, mount.Command...)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: m.namespace,
			Labels: map[string]string{
				mounterAppLabel:    mounterAppValue,
				mounterDriverLabel: m.driverName,
			},
			Annotations: map[string]string{
				mounterVolumeAnnot:  volumeID,
				mounterStagingAnnot: stagingPath,
			},
		},
		Spec: corev1.PodSpec{
			NodeName:                      m.nodeName,
			RestartPolicy:                 corev1.RestartPolicyAlways,
			PriorityClassName:             "system-node-critical",
			HostNetwork:                   true,
			DNSPolicy:                     corev1.DNSClusterFirstWithHostNet,
			AutomountServiceAccountToken:  &automount,
			EnableServiceLinks:            &automount,
			TerminationGracePeriodSeconds: &grace,
			Tolerations:                   []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
			Containers: []corev1.Container{{
				Name:                     mounterContainer,
				Image:                    image,
				Command:                  command,
				Env:                      env,
				SecurityContext:          &corev1.SecurityContext{Privileged: &privileged},
				TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
				Resources: corev1.ResourceRequirements{Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("10m"),
					corev1.ResourceMemory: resource.MustParse("64Mi"),
				}},
				VolumeMounts: []corev1.VolumeMount{{
					Name:             "staging",
					MountPath:        parent,
					MountPropagation: &bidirectional,
				}},
			}},
			Volumes: []corev1.Volume{{
				Name: "staging",
				VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{
					Path: parent,
					Type: &hostPathDirectory,
				}},
			}},
		},
	}
	// Mounter pods are deleted with their node.
	if node, err := m.client.CoreV1().Nodes().Get(ctx, m.nodeName, metav1.GetOptions{}); err == nil {
		pod.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: "v1",
			Kind:       "Node",
			Name:       node.Name,
			UID:        node.UID,
		}}
	} else {
		m.logger.Warn("mounter pod gets no owner, get node failed", "error", err)
	}
	return pod
}
