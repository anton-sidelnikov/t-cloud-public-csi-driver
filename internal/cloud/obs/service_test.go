package obs

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/opentelekomcloud/gophertelekomcloud/openstack/obs"

	"t-cloud-public-csi-driver/internal/backend"
	"t-cloud-public-csi-driver/internal/config"
)

type fakeBucket struct {
	pfs     bool
	quota   int64
	objects map[string]bool
	uploads []upload
}

// fakeAPI keeps buckets in memory. In PFS buckets, an object whose key is a prefix of
// another key is a directory that cannot be deleted while it has entries.
type fakeAPI struct {
	buckets   map[string]*fakeBucket
	createErr error
	// ownedConflict answers BucketAlreadyOwnedByYou for an existing bucket; OBS answers
	// success instead.
	ownedConflict bool
	pageSize      int
	deletes       int
	aborts        int
}

func newFakeAPI() *fakeAPI {
	return &fakeAPI{buckets: map[string]*fakeBucket{}, pageSize: listPageSize}
}

func obsErr(status int, code string) error {
	e := obs.ObsError{Code: code}
	e.StatusCode = status
	return e
}

func (f *fakeAPI) bucket(name string) (*fakeBucket, error) {
	b, ok := f.buckets[name]
	if !ok {
		return nil, obsErr(http.StatusNotFound, codeNoSuchBucket)
	}
	return b, nil
}

func (f *fakeAPI) CreateBucket(_ context.Context, name, _ string, pfs bool) error {
	if f.createErr != nil {
		return f.createErr
	}
	if _, ok := f.buckets[name]; ok {
		if f.ownedConflict {
			return obsErr(http.StatusConflict, codeAlreadyOwnedByYou)
		}
		return nil
	}
	f.buckets[name] = &fakeBucket{pfs: pfs, objects: map[string]bool{}}
	return nil
}

func (f *fakeAPI) IsPFS(_ context.Context, name string) (bool, error) {
	b, ok := f.buckets[name]
	if !ok {
		return false, obsErr(http.StatusNotFound, "")
	}
	return b.pfs, nil
}

func (f *fakeAPI) SetQuota(_ context.Context, name string, bytes int64) error {
	b, err := f.bucket(name)
	if err != nil {
		return err
	}
	b.quota = bytes
	return nil
}

func (f *fakeAPI) Quota(_ context.Context, name string) (int64, error) {
	b, err := f.bucket(name)
	if err != nil {
		return 0, err
	}
	return b.quota, nil
}

func (f *fakeAPI) StorageInfo(_ context.Context, name string) (int64, int64, error) {
	b, err := f.bucket(name)
	if err != nil {
		return 0, 0, err
	}
	return int64(len(b.objects)) * 10, int64(len(b.objects)), nil
}

func (f *fakeAPI) DeleteBucket(_ context.Context, name string) error {
	b, err := f.bucket(name)
	if err != nil {
		return err
	}
	if len(b.objects) > 0 || len(b.uploads) > 0 {
		return obsErr(http.StatusConflict, codeBucketNotEmpty)
	}
	delete(f.buckets, name)
	return nil
}

func (f *fakeAPI) ListObjects(_ context.Context, name, marker string) ([]string, bool, error) {
	b, err := f.bucket(name)
	if err != nil {
		return nil, false, err
	}
	var keys []string
	for key := range b.objects {
		if key > marker {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	if len(keys) > f.pageSize {
		return keys[:f.pageSize], true, nil
	}
	return keys, false, nil
}

func (f *fakeAPI) DeleteObjects(_ context.Context, name string, keys []string) ([]string, error) {
	b, err := f.bucket(name)
	if err != nil {
		return nil, err
	}
	f.deletes++
	var failed []string
	for _, key := range keys {
		if b.pfs && strings.HasSuffix(key, "/") && slices.ContainsFunc(slices.Collect(maps.Keys(b.objects)), func(other string) bool {
			return other != key && strings.HasPrefix(other, key)
		}) {
			failed = append(failed, key)
			continue
		}
		delete(b.objects, key)
	}
	return failed, nil
}

func (f *fakeAPI) ListUploads(_ context.Context, name string) ([]upload, error) {
	b, err := f.bucket(name)
	if err != nil {
		return nil, err
	}
	return slices.Clone(b.uploads), nil
}

func (f *fakeAPI) AbortUpload(_ context.Context, name string, u upload) error {
	b, err := f.bucket(name)
	if err != nil {
		return err
	}
	f.aborts++
	b.uploads = slices.DeleteFunc(b.uploads, func(other upload) bool { return other == u })
	return nil
}

func testService(api bucketAPI) *Service {
	return newService(config.Config{Region: "eu-de"}, api)
}

func TestCreateVolume(t *testing.T) {
	for _, ownedConflict := range []bool{false, true} {
		api := newFakeAPI()
		api.ownedConflict = ownedConflict
		svc := testService(api)
		ctx := context.Background()

		vol, err := svc.CreateVolume(ctx, backend.CreateVolumeRequest{Name: "pvc-1", SizeBytes: 5, VolumeType: "pfs", DeleteData: true})
		if err != nil {
			t.Fatal(err)
		}
		if vol.ID != "pvc-1" || vol.VolumeType != "pfs" || !vol.DeleteData || !api.buckets["pvc-1"].pfs || api.buckets["pvc-1"].quota != 5 {
			t.Fatalf("unexpected volume %+v, bucket %+v", vol, api.buckets["pvc-1"])
		}

		if _, err := svc.CreateVolume(ctx, backend.CreateVolumeRequest{Name: "pvc-1", SizeBytes: 5, VolumeType: "pfs"}); err != nil {
			t.Fatalf("ownedConflict=%t: retry failed: %v", ownedConflict, err)
		}
		if _, err := svc.CreateVolume(ctx, backend.CreateVolumeRequest{Name: "pvc-1", VolumeType: "object"}); !errors.Is(err, backend.ErrVolumeAlreadyExists) {
			t.Fatalf("ownedConflict=%t: type mismatch error = %v", ownedConflict, err)
		}

		api.createErr = obsErr(http.StatusConflict, codeNameTaken)
		if _, err := svc.CreateVolume(ctx, backend.CreateVolumeRequest{Name: "pvc-2"}); !errors.Is(err, backend.ErrVolumeAlreadyExists) {
			t.Fatalf("name taken error = %v", err)
		}
	}
}

func TestDeleteVolume(t *testing.T) {
	api := newFakeAPI()
	svc := testService(api)
	ctx := context.Background()
	api.buckets["full"] = &fakeBucket{objects: map[string]bool{"a": true}}

	if err := svc.DeleteVolume(ctx, "full"); !errors.Is(err, backend.ErrVolumeOperationNotSupported) {
		t.Fatalf("non-empty bucket error = %v", err)
	}
	if err := svc.DeleteVolume(ctx, "full:data"); !errors.Is(err, backend.ErrVolumeOperationNotSupported) {
		t.Fatalf("prefix volume error = %v", err)
	}
	if err := svc.DeleteVolumeWithData(ctx, "full:data"); !errors.Is(err, backend.ErrVolumeOperationNotSupported) {
		t.Fatalf("prefix volume with data error = %v", err)
	}
	if err := svc.DeleteVolume(ctx, "missing"); err != nil {
		t.Fatalf("missing bucket error = %v", err)
	}
	if err := svc.DeleteVolumeWithData(ctx, "missing"); err != nil {
		t.Fatalf("missing bucket with data error = %v", err)
	}
	if _, ok := api.buckets["full"]; !ok {
		t.Fatal("non-empty bucket deleted")
	}
}

func TestDeleteVolumeWithDataDeletesDirectoriesInPasses(t *testing.T) {
	api := newFakeAPI()
	api.pageSize = 2
	svc := testService(api)
	objects := map[string]bool{}
	for _, key := range []string{"a/", "a/b/", "a/b/c", "a/b/d", "a/e", "f"} {
		objects[key] = true
	}
	api.buckets["pfs"] = &fakeBucket{pfs: true, objects: objects, uploads: []upload{{Key: "big", ID: "1"}}}

	if err := svc.DeleteVolumeWithData(context.Background(), "pfs"); err != nil {
		t.Fatal(err)
	}
	if _, ok := api.buckets["pfs"]; ok {
		t.Fatal("bucket not deleted")
	}
	if api.aborts != 1 {
		t.Fatalf("aborts = %d", api.aborts)
	}
}

type stuckAPI struct {
	*fakeAPI
}

func (s stuckAPI) DeleteObjects(_ context.Context, _ string, keys []string) ([]string, error) {
	return keys, nil
}

func TestDeleteVolumeWithDataStopsWithoutProgress(t *testing.T) {
	api := newFakeAPI()
	api.buckets["bkt"] = &fakeBucket{objects: map[string]bool{"x": true}}
	err := testService(stuckAPI{api}).DeleteVolumeWithData(context.Background(), "bkt")
	if err == nil || !strings.Contains(err.Error(), "could not be deleted") {
		t.Fatalf("error = %v", err)
	}
}

func TestExpandAndUsage(t *testing.T) {
	api := newFakeAPI()
	svc := testService(api)
	ctx := context.Background()
	api.buckets["bkt"] = &fakeBucket{pfs: true, objects: map[string]bool{"x": true, "y": true}}

	if size, err := svc.ExpandVolume(ctx, "bkt", 100); err != nil || size != 100 || api.buckets["bkt"].quota != 100 {
		t.Fatalf("expand = %d, %v", size, err)
	}
	if _, err := svc.ExpandVolume(ctx, "bkt:p", 200); !errors.Is(err, backend.ErrVolumeOperationNotSupported) {
		t.Fatalf("prefix expand error = %v", err)
	}
	if _, err := svc.ExpandVolume(ctx, "missing", 200); !errors.Is(err, backend.ErrVolumeNotFound) {
		t.Fatalf("missing expand error = %v", err)
	}

	usage, err := svc.VolumeUsage(ctx, "bkt:p")
	if err != nil || usage != (backend.VolumeUsage{TotalBytes: 100, UsedBytes: 20, Objects: 2}) {
		t.Fatalf("usage = %+v, %v", usage, err)
	}
	if _, err := svc.VolumeUsage(ctx, "missing"); !errors.Is(err, backend.ErrVolumeNotFound) {
		t.Fatalf("missing usage error = %v", err)
	}

	vol, err := svc.GetVolume(ctx, "bkt:p")
	if err != nil || vol.ID != "bkt:p" || vol.Name != "bkt" || vol.SizeBytes != 100 || vol.VolumeType != "pfs" {
		t.Fatalf("volume = %+v, %v", vol, err)
	}
	if _, err := svc.GetVolume(ctx, "missing"); !errors.Is(err, backend.ErrVolumeNotFound) {
		t.Fatalf("missing volume error = %v", err)
	}
}
