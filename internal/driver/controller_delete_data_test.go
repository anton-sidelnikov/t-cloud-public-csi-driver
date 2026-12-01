package driver

import (
	"context"
	"errors"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"t-cloud-public-csi-driver/internal/backend"
	backendobs "t-cloud-public-csi-driver/internal/backend/obs"
	"t-cloud-public-csi-driver/internal/config"
)

func TestKubeDeleteDataLookup(t *testing.T) {
	const driverName = "csi.obs.tcloudpublic.com"
	pv := func(name, handle string, annotations, attributes map[string]string) *corev1.PersistentVolume {
		return &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: annotations},
			Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{Driver: driverName, VolumeHandle: handle, VolumeAttributes: attributes},
			}},
		}
	}
	annotation := backend.DeleteDataAnnotation(driverName)
	client := fake.NewClientset(
		pv("attr", "bucket-attr", nil, map[string]string{"deleteData": "true"}),
		pv("override", "bucket-override", map[string]string{annotation: "false"}, map[string]string{"deleteData": "true"}),
		pv("annotated", "bucket-annotated", map[string]string{annotation: "true"}, nil),
		pv("invalid", "bucket-invalid", map[string]string{annotation: "yes"}, nil),
		pv("plain", "bucket-plain", nil, nil),
	)
	lookup := &kubeDeleteDataLookup{driverName: driverName, client: client}
	for handle, want := range map[string]bool{
		"bucket-attr": true, "bucket-override": false, "bucket-annotated": true, "bucket-plain": false, "bucket-missing": false,
	} {
		got, err := lookup.DeleteData(context.Background(), handle)
		if err != nil || got != want {
			t.Fatalf("DeleteData(%s) = %v, %v; want %v", handle, got, err, want)
		}
	}
	if _, err := lookup.DeleteData(context.Background(), "bucket-invalid"); err == nil {
		t.Fatal("invalid annotation accepted")
	}
}

type fakeDataDeleter struct {
	fakeControllerService
	deleteWithDataID string
}

func (f *fakeDataDeleter) DeleteVolumeWithData(_ context.Context, volumeID string) error {
	f.deleteWithDataID = volumeID
	return nil
}

type fakeDeleteDataLookup struct {
	deleteData bool
	err        error
}

func (f fakeDeleteDataLookup) DeleteData(context.Context, string) (bool, error) {
	return f.deleteData, f.err
}

func TestDeleteVolumeUsesDeleteDataLookup(t *testing.T) {
	for _, tt := range []struct {
		lookup                   fakeDeleteDataLookup
		wantDelete, wantWithData string
		wantCode                 codes.Code
	}{
		{lookup: fakeDeleteDataLookup{deleteData: true}, wantWithData: "bucket-1"},
		{lookup: fakeDeleteDataLookup{}, wantDelete: "bucket-1"},
		{lookup: fakeDeleteDataLookup{err: errors.New("forbidden")}, wantCode: codes.Internal},
	} {
		service := &fakeDataDeleter{}
		server := newControllerServer(config.Config{}, backendobs.New("eu-de", "", false), service)
		server.deleteData = tt.lookup
		_, err := server.DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: "bucket-1"})
		if tt.wantCode != codes.OK {
			assertCode(t, err, tt.wantCode)
		} else if err != nil {
			t.Fatal(err)
		}
		if service.deleteVolumeID != tt.wantDelete || service.deleteWithDataID != tt.wantWithData {
			t.Fatalf("lookup %+v: delete %q, with data %q", tt.lookup, service.deleteVolumeID, service.deleteWithDataID)
		}
	}
}
