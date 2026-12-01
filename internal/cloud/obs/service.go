package obs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"

	golangsdk "github.com/opentelekomcloud/gophertelekomcloud"
	"github.com/opentelekomcloud/gophertelekomcloud/openstack/obs"

	"t-cloud-public-csi-driver/internal/backend"
	backendobs "t-cloud-public-csi-driver/internal/backend/obs"
	"t-cloud-public-csi-driver/internal/config"
)

// Error codes of the OBS API.
const (
	codeNoSuchBucket      = "NoSuchBucket"
	codeAlreadyOwnedByYou = "BucketAlreadyOwnedByYou"
	codeNameTaken         = "BucketAlreadyExists"
	codeBucketNotEmpty    = "BucketNotEmpty"
	codeTooManyBuckets    = "TooManyBuckets"

	// listPageSize is the maximum of ListObjects and DeleteObjects.
	listPageSize = 1000
)

type upload struct {
	Key, ID string
}

// bucketAPI is the subset of the OBS API used by the service.
type bucketAPI interface {
	CreateBucket(ctx context.Context, name, region string, pfs bool) error
	// IsPFS reports whether the bucket is a parallel file system.
	IsPFS(ctx context.Context, name string) (bool, error)
	SetQuota(ctx context.Context, name string, bytes int64) error
	Quota(ctx context.Context, name string) (int64, error)
	StorageInfo(ctx context.Context, name string) (size, objects int64, err error)
	DeleteBucket(ctx context.Context, name string) error
	// ListObjects returns up to listPageSize keys after marker.
	ListObjects(ctx context.Context, name, marker string) (keys []string, truncated bool, err error)
	// DeleteObjects returns the keys that were not deleted.
	DeleteObjects(ctx context.Context, name string, keys []string) (failed []string, err error)
	// ListUploads returns up to listPageSize unfinished multipart uploads.
	ListUploads(ctx context.Context, name string) ([]upload, error)
	AbortUpload(ctx context.Context, name string, u upload) error
}

type sdkAPI struct {
	clients *Clients
}

func (a sdkAPI) CreateBucket(ctx context.Context, name, region string, pfs bool) error {
	client, err := a.clients.Client(ctx)
	if err != nil {
		return err
	}
	_, err = client.CreateBucket(&obs.CreateBucketInput{
		Bucket:            name,
		ACL:               obs.AclPrivate,
		BucketLocation:    obs.BucketLocation{Location: region},
		IsFSFileInterface: pfs,
	})
	return err
}

func (a sdkAPI) IsPFS(ctx context.Context, name string) (bool, error) {
	client, err := a.clients.Client(ctx)
	if err != nil {
		return false, err
	}
	out, err := client.GetBucketMetadata(&obs.GetBucketMetadataInput{Bucket: name})
	if err != nil {
		return false, err
	}
	return out.FSStatus == obs.FSStatusEnabled, nil
}

func (a sdkAPI) SetQuota(ctx context.Context, name string, bytes int64) error {
	client, err := a.clients.Client(ctx)
	if err != nil {
		return err
	}
	_, err = client.SetBucketQuota(&obs.SetBucketQuotaInput{Bucket: name, BucketQuota: obs.BucketQuota{Quota: bytes}})
	return err
}

func (a sdkAPI) Quota(ctx context.Context, name string) (int64, error) {
	client, err := a.clients.Client(ctx)
	if err != nil {
		return 0, err
	}
	out, err := client.GetBucketQuota(name)
	if err != nil {
		return 0, err
	}
	return out.Quota, nil
}

func (a sdkAPI) StorageInfo(ctx context.Context, name string) (int64, int64, error) {
	client, err := a.clients.Client(ctx)
	if err != nil {
		return 0, 0, err
	}
	out, err := client.GetBucketStorageInfo(name)
	if err != nil {
		return 0, 0, err
	}
	return out.Size, int64(out.ObjectNumber), nil
}

func (a sdkAPI) DeleteBucket(ctx context.Context, name string) error {
	client, err := a.clients.Client(ctx)
	if err != nil {
		return err
	}
	_, err = client.DeleteBucket(name)
	return err
}

func (a sdkAPI) ListObjects(ctx context.Context, name, marker string) ([]string, bool, error) {
	client, err := a.clients.Client(ctx)
	if err != nil {
		return nil, false, err
	}
	out, err := client.ListObjects(&obs.ListObjectsInput{
		Bucket: name, Marker: marker, ListObjsInput: obs.ListObjsInput{MaxKeys: listPageSize},
	})
	if err != nil {
		return nil, false, err
	}
	keys := make([]string, 0, len(out.Contents))
	for _, content := range out.Contents {
		keys = append(keys, content.Key)
	}
	return keys, out.IsTruncated, nil
}

func (a sdkAPI) DeleteObjects(ctx context.Context, name string, keys []string) ([]string, error) {
	client, err := a.clients.Client(ctx)
	if err != nil {
		return nil, err
	}
	input := &obs.DeleteObjectsInput{Bucket: name, Quiet: true}
	for _, key := range keys {
		input.Objects = append(input.Objects, obs.ObjectToDelete{Key: key})
	}
	out, err := client.DeleteObjects(input)
	if err != nil {
		return nil, err
	}
	failed := make([]string, 0, len(out.Errors))
	for _, e := range out.Errors {
		failed = append(failed, e.Key)
	}
	return failed, nil
}

func (a sdkAPI) ListUploads(ctx context.Context, name string) ([]upload, error) {
	client, err := a.clients.Client(ctx)
	if err != nil {
		return nil, err
	}
	out, err := client.ListMultipartUploads(&obs.ListMultipartUploadsInput{Bucket: name, MaxUploads: listPageSize})
	if err != nil {
		return nil, err
	}
	uploads := make([]upload, 0, len(out.Uploads))
	for _, u := range out.Uploads {
		uploads = append(uploads, upload{Key: u.Key, ID: u.UploadId})
	}
	return uploads, nil
}

func (a sdkAPI) AbortUpload(ctx context.Context, name string, u upload) error {
	client, err := a.clients.Client(ctx)
	if err != nil {
		return err
	}
	_, err = client.AbortMultipartUpload(&obs.AbortMultipartUploadInput{Bucket: name, Key: u.Key, UploadId: u.ID})
	return err
}

type Service struct {
	cfg    config.Config
	api    bucketAPI
	logger *slog.Logger
}

func NewService(cfg config.Config, authOpts golangsdk.AuthOptions) (*Service, error) {
	clients, err := NewClients(cfg, authOpts)
	if err != nil {
		return nil, err
	}
	return newService(cfg, sdkAPI{clients: clients}), nil
}

func newService(cfg config.Config, api bucketAPI) *Service {
	return &Service{
		cfg:    cfg,
		api:    api,
		logger: slog.Default().With("component", "obs-service", "region", cfg.Region),
	}
}

// CreateVolume is idempotent by name: an own bucket of the requested type is reused. The
// requested size is set as the bucket quota.
func (s *Service) CreateVolume(ctx context.Context, req backend.CreateVolumeRequest) (*backend.Volume, error) {
	ctx, cancel := s.withTimeout(ctx)
	defer cancel()
	pfs := req.VolumeType == backendobs.BucketTypePFS
	logger := s.logger.With("bucket", req.Name, "bucket_type", req.VolumeType)

	logger.Info("creating OBS bucket")
	err := s.api.CreateBucket(ctx, req.Name, s.cfg.Region, pfs)
	switch {
	case err == nil, hasCode(err, codeAlreadyOwnedByYou):
		// Creating an own bucket again succeeds whatever bucket type is requested.
		isPFS, err := s.api.IsPFS(ctx, req.Name)
		if err != nil {
			return nil, fmt.Errorf("get metadata of OBS bucket %s: %w", req.Name, err)
		}
		if isPFS != pfs {
			return nil, fmt.Errorf("OBS bucket %s exists with a different bucket type: %w", req.Name, backend.ErrVolumeAlreadyExists)
		}
	case hasCode(err, codeNameTaken):
		return nil, fmt.Errorf("OBS bucket name %s is used by another account: %w", req.Name, backend.ErrVolumeAlreadyExists)
	case hasCode(err, codeTooManyBuckets):
		return nil, fmt.Errorf("create OBS bucket %s: the bucket quota is exhausted: %w", req.Name, err)
	default:
		logger.Error("create OBS bucket request failed", "error", err)
		return nil, fmt.Errorf("create OBS bucket %s: %w", req.Name, err)
	}

	if req.SizeBytes > 0 {
		if err := s.api.SetQuota(ctx, req.Name, req.SizeBytes); err != nil {
			logger.Error("setting the bucket quota failed", "error", err)
			return nil, fmt.Errorf("set quota of OBS bucket %s: %w", req.Name, err)
		}
	}
	logger.Info("OBS bucket created", "quota_bytes", req.SizeBytes)
	return &backend.Volume{
		ID:         req.Name,
		Name:       req.Name,
		VolumeType: bucketType(pfs),
		SizeBytes:  req.SizeBytes,
		DeleteData: req.DeleteData,
		Condition:  backend.VolumeCondition{Message: "OBS bucket is available"},
	}, nil
}

// DeleteVolume deletes the bucket. The API refuses to delete buckets that contain objects.
func (s *Service) DeleteVolume(ctx context.Context, volumeID string) error {
	return s.deleteVolume(ctx, volumeID, false)
}

// DeleteVolumeWithData deletes all objects and unfinished multipart uploads of the bucket,
// then the bucket. A timeout leaves the remaining objects for the next attempt.
func (s *Service) DeleteVolumeWithData(ctx context.Context, volumeID string) error {
	return s.deleteVolume(ctx, volumeID, true)
}

func (s *Service) deleteVolume(ctx context.Context, volumeID string, deleteData bool) error {
	bucket, prefix, err := backendobs.ParseVolumeID(volumeID)
	if err != nil {
		s.logger.Warn("not deleting a volume with an invalid ID", "volume_id", volumeID, "error", err)
		return nil
	}
	if prefix != "" {
		return fmt.Errorf("volume %s is the prefix %q of OBS bucket %s, which is not deleted; use the Retain reclaim policy: %w", volumeID, prefix, bucket, backend.ErrVolumeOperationNotSupported)
	}
	ctx, cancel := s.withTimeout(ctx)
	defer cancel()
	logger := s.logger.With("bucket", bucket, "delete_data", deleteData)

	if deleteData {
		logger.Info("deleting the data of OBS bucket")
		if err := s.deleteData(ctx, bucket); err != nil {
			if isNotFound(err) {
				logger.Info("OBS bucket already deleted")
				return nil
			}
			logger.Error("deleting the data of OBS bucket failed", "error", err)
			return fmt.Errorf("delete data of OBS bucket %s: %w", bucket, err)
		}
	}

	logger.Info("deleting OBS bucket")
	err = s.api.DeleteBucket(ctx, bucket)
	switch {
	case err == nil:
		logger.Info("OBS bucket deleted")
		return nil
	case isNotFound(err):
		logger.Info("OBS bucket already deleted")
		return nil
	case hasCode(err, codeBucketNotEmpty):
		logger.Warn("OBS bucket is not empty")
		return fmt.Errorf("OBS bucket %s is not empty; delete its objects or request deleting the data: %w", bucket, backend.ErrVolumeOperationNotSupported)
	default:
		logger.Error("delete OBS bucket request failed", "error", err)
		return fmt.Errorf("delete OBS bucket %s: %w", bucket, err)
	}
}

// deleteData deletes all objects in passes over the bucket. Each page is deleted in reverse
// order, so that in a parallel file system the entries of a directory go before the
// directory; a directory whose entries are on a later page fails and is deleted in the next
// pass.
func (s *Service) deleteData(ctx context.Context, bucket string) error {
	deleted := 0
	for {
		passDeleted, passFailed := 0, []string(nil)
		marker := ""
		for {
			keys, truncated, err := s.api.ListObjects(ctx, bucket, marker)
			if err != nil {
				return fmt.Errorf("list objects: %w", err)
			}
			if len(keys) == 0 {
				break
			}
			marker = keys[len(keys)-1]
			slices.Reverse(keys)
			failed, err := s.api.DeleteObjects(ctx, bucket, keys)
			if err != nil {
				return fmt.Errorf("delete objects: %w", err)
			}
			passDeleted += len(keys) - len(failed)
			passFailed = append(passFailed, failed...)
			if !truncated {
				break
			}
		}
		deleted += passDeleted
		if len(passFailed) == 0 {
			break
		}
		if passDeleted == 0 {
			return fmt.Errorf("%d objects could not be deleted, for example %q", len(passFailed), passFailed[0])
		}
	}
	aborted := map[upload]bool{}
	for {
		uploads, err := s.api.ListUploads(ctx, bucket)
		if err != nil {
			return fmt.Errorf("list multipart uploads: %w", err)
		}
		progress := false
		for _, u := range uploads {
			if aborted[u] {
				continue
			}
			if err := s.api.AbortUpload(ctx, bucket, u); err != nil && !hasCode(err, "NoSuchUpload") {
				return fmt.Errorf("abort multipart upload of %q: %w", u.Key, err)
			}
			aborted[u] = true
			progress = true
		}
		if !progress {
			break
		}
	}
	s.logger.Info("deleted the data of OBS bucket", "bucket", bucket, "objects", deleted, "multipart_uploads", len(aborted))
	return nil
}

// ExpandVolume sets the bucket quota to the new size.
func (s *Service) ExpandVolume(ctx context.Context, volumeID string, newSizeBytes int64) (int64, error) {
	bucket, prefix, err := backendobs.ParseVolumeID(volumeID)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", err, backend.ErrVolumeNotFound)
	}
	if prefix != "" {
		return 0, fmt.Errorf("volume %s is the prefix %q of OBS bucket %s, whose quota is not changed: %w", volumeID, prefix, bucket, backend.ErrVolumeOperationNotSupported)
	}
	ctx, cancel := s.withTimeout(ctx)
	defer cancel()
	s.logger.Info("setting OBS bucket quota", "bucket", bucket, "quota_bytes", newSizeBytes)
	if err := s.api.SetQuota(ctx, bucket, newSizeBytes); err != nil {
		if isNotFound(err) {
			return 0, fmt.Errorf("OBS bucket %s: %w", bucket, backend.ErrVolumeNotFound)
		}
		return 0, fmt.Errorf("set quota of OBS bucket %s: %w", bucket, err)
	}
	return newSizeBytes, nil
}

// GetVolume returns the bucket of a volume with its quota as size. For a prefix volume the
// bucket is returned with the volume ID.
func (s *Service) GetVolume(ctx context.Context, volumeID string) (*backend.Volume, error) {
	bucket, _, err := backendobs.ParseVolumeID(volumeID)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", err, backend.ErrVolumeNotFound)
	}
	ctx, cancel := s.withTimeout(ctx)
	defer cancel()
	pfs, err := s.api.IsPFS(ctx, bucket)
	if err != nil {
		if isNotFound(err) {
			return nil, fmt.Errorf("OBS bucket %s: %w", bucket, backend.ErrVolumeNotFound)
		}
		return nil, fmt.Errorf("get metadata of OBS bucket %s: %w", bucket, err)
	}
	quota, err := s.api.Quota(ctx, bucket)
	if err != nil {
		return nil, fmt.Errorf("get quota of OBS bucket %s: %w", bucket, err)
	}
	return &backend.Volume{
		ID:         volumeID,
		Name:       bucket,
		VolumeType: bucketType(pfs),
		SizeBytes:  quota,
		Condition:  backend.VolumeCondition{Message: "OBS bucket is available"},
	}, nil
}

// VolumeUsage returns the quota and the used space of the bucket; for a prefix volume
// those of the whole bucket. OBS updates the used space with a delay.
func (s *Service) VolumeUsage(ctx context.Context, volumeID string) (backend.VolumeUsage, error) {
	bucket, _, err := backendobs.ParseVolumeID(volumeID)
	if err != nil {
		return backend.VolumeUsage{}, fmt.Errorf("%w: %w", err, backend.ErrVolumeNotFound)
	}
	ctx, cancel := s.withTimeout(ctx)
	defer cancel()
	quota, err := s.api.Quota(ctx, bucket)
	if err != nil {
		if isNotFound(err) {
			return backend.VolumeUsage{}, fmt.Errorf("OBS bucket %s: %w", bucket, backend.ErrVolumeNotFound)
		}
		return backend.VolumeUsage{}, fmt.Errorf("get quota of OBS bucket %s: %w", bucket, err)
	}
	size, objects, err := s.api.StorageInfo(ctx, bucket)
	if err != nil {
		return backend.VolumeUsage{}, fmt.Errorf("get storage info of OBS bucket %s: %w", bucket, err)
	}
	return backend.VolumeUsage{TotalBytes: quota, UsedBytes: size, Objects: objects}, nil
}

func (s *Service) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if s.cfg.Timeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, s.cfg.Timeout)
}

func bucketType(pfs bool) string {
	if pfs {
		return backendobs.BucketTypePFS
	}
	return backendobs.BucketTypeObject
}

func hasCode(err error, code string) bool {
	var obsErr obs.ObsError
	return errors.As(err, &obsErr) && obsErr.Code == code
}

// isNotFound reports a missing bucket; HEAD requests return 404 without an error code.
func isNotFound(err error) bool {
	var obsErr obs.ObsError
	return errors.As(err, &obsErr) && (obsErr.Code == codeNoSuchBucket || obsErr.StatusCode == http.StatusNotFound && obsErr.Code == "")
}
