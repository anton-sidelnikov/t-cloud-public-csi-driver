package driver

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"t-cloud-public-csi-driver/internal/backend"
)

// deleteDataLookup reports whether the PersistentVolume of a volume requests deleting the
// data with the volume. DeleteVolume gets only the volume ID, so the request is read from
// the PersistentVolume, which the provisioner keeps until DeleteVolume succeeds.
type deleteDataLookup interface {
	DeleteData(ctx context.Context, volumeID string) (bool, error)
}

type kubeDeleteDataLookup struct {
	driverName string
	client     kubernetes.Interface
}

func newDeleteDataLookup(driverName string) (deleteDataLookup, error) {
	client, err := newInClusterKubeClient()
	if err != nil {
		return nil, fmt.Errorf("create kubernetes client: %w", err)
	}
	return &kubeDeleteDataLookup{driverName: driverName, client: client}, nil
}

// DeleteData uses the PV annotation "<driver>/delete-data" if set, otherwise the volume
// attribute deleteData. Without a PersistentVolume the data is kept.
func (l *kubeDeleteDataLookup) DeleteData(ctx context.Context, volumeID string) (bool, error) {
	pvs, err := l.client.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return false, fmt.Errorf("list persistent volumes: %w", err)
	}
	for _, pv := range pvs.Items {
		source := pv.Spec.CSI
		if source == nil || source.Driver != l.driverName || source.VolumeHandle != volumeID {
			continue
		}
		if value, ok := pv.Annotations[backend.DeleteDataAnnotation(l.driverName)]; ok {
			return parseDeleteData(value, "annotation "+backend.DeleteDataAnnotation(l.driverName), pv.Name)
		}
		if value, ok := source.VolumeAttributes[backend.DeleteDataKey]; ok {
			return parseDeleteData(value, "volume attribute "+backend.DeleteDataKey, pv.Name)
		}
		return false, nil
	}
	return false, nil
}

func parseDeleteData(value, source, pvName string) (bool, error) {
	deleteData, err := strconv.ParseBool(strings.TrimSpace(value))
	if err != nil {
		return false, fmt.Errorf("%s of persistent volume %s must be true or false, got %q", source, pvName, value)
	}
	return deleteData, nil
}
