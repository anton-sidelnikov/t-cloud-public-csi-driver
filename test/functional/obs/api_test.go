//go:build functional

package obsfunctional

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	sdkobs "github.com/opentelekomcloud/gophertelekomcloud/openstack/obs"

	"t-cloud-public-csi-driver/internal/backend"
	backendobs "t-cloud-public-csi-driver/internal/backend/obs"
	"t-cloud-public-csi-driver/internal/cloud/accesskeys"
	"t-cloud-public-csi-driver/internal/cloud/obs"
	"t-cloud-public-csi-driver/internal/config"
)

const (
	bucketPrefix = "tcpcsi-func-"
	gib          = int64(1) << 30
)

func testBucketName(kind string) string {
	return fmt.Sprintf("%s%s-%d", bucketPrefix, kind, time.Now().UnixNano())
}

func testContext(t *testing.T) context.Context {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

func newClient(t *testing.T) *sdkobs.ObsClient {
	t.Helper()

	return newClientFor(t, loadConfig(t))
}

func newClientFor(t *testing.T, cfg config.Config) *sdkobs.ObsClient {
	t.Helper()

	clients, err := obs.NewClients(cfg, accesskeys.AuthOptions(cfg))
	if err != nil {
		t.Fatalf("NewClients: %v", err)
	}
	client, err := clients.Client(testContext(t))
	if err != nil {
		t.Fatalf("Client: %v", err)
	}
	return client
}

func putObject(t *testing.T, client *sdkobs.ObsClient, bucket, key, body string) {
	t.Helper()

	input := &sdkobs.PutObjectInput{Body: strings.NewReader(body)}
	input.Bucket, input.Key = bucket, key
	if _, err := client.PutObject(input); err != nil {
		t.Fatalf("put object %s/%s: %v", bucket, key, err)
	}
}

// createBucket creates a bucket through the service and deletes it with its data at cleanup.
func createBucket(t *testing.T, service *obs.Service, name, bucketType string, size int64) *backend.Volume {
	t.Helper()

	vol, err := service.CreateVolume(testContext(t), backend.CreateVolumeRequest{Name: name, SizeBytes: size, VolumeType: bucketType})
	if err != nil {
		t.Fatalf("create bucket %s: %v", name, err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		if err := service.DeleteVolumeWithData(ctx, name); err != nil {
			t.Errorf("cleanup bucket %s: %v", name, err)
		}
	})
	return vol
}

func TestBucketLifecycle(t *testing.T) {
	service := newService(t)
	ctx := testContext(t)
	name := testBucketName("pfs")

	t.Log("step: create a parallel file system with a quota of 1 GiB")
	vol := createBucket(t, service, name, backendobs.BucketTypePFS, gib)
	if vol.VolumeType != backendobs.BucketTypePFS {
		t.Fatalf("bucket type %q, want %q", vol.VolumeType, backendobs.BucketTypePFS)
	}

	t.Log("step: create the same bucket again")
	if _, err := service.CreateVolume(ctx, backend.CreateVolumeRequest{Name: name, SizeBytes: gib, VolumeType: backendobs.BucketTypePFS}); err != nil {
		t.Fatalf("repeated create: %v", err)
	}

	t.Log("step: refuse the same name with another bucket type")
	_, err := service.CreateVolume(ctx, backend.CreateVolumeRequest{Name: name, SizeBytes: gib, VolumeType: backendobs.BucketTypeObject})
	if !errors.Is(err, backend.ErrVolumeAlreadyExists) {
		t.Fatalf("create with another type: %v, want ErrVolumeAlreadyExists", err)
	}

	t.Log("step: read the bucket")
	got, err := service.GetVolume(ctx, name)
	if err != nil {
		t.Fatalf("GetVolume: %v", err)
	}
	if got.SizeBytes != gib || got.VolumeType != backendobs.BucketTypePFS {
		t.Fatalf("GetVolume = size %d type %q, want %d %q", got.SizeBytes, got.VolumeType, gib, backendobs.BucketTypePFS)
	}

	t.Log("step: expand the quota to 2 GiB")
	if _, err := service.ExpandVolume(ctx, name, 2*gib); err != nil {
		t.Fatalf("ExpandVolume: %v", err)
	}
	usage, err := service.VolumeUsage(ctx, name)
	if err != nil {
		t.Fatalf("VolumeUsage: %v", err)
	}
	if usage.TotalBytes != 2*gib {
		t.Fatalf("quota %d after expand, want %d", usage.TotalBytes, 2*gib)
	}

	t.Log("step: read a missing bucket")
	if _, err := service.GetVolume(ctx, testBucketName("missing")); !errors.Is(err, backend.ErrVolumeNotFound) {
		t.Fatalf("GetVolume of a missing bucket: %v, want ErrVolumeNotFound", err)
	}
}

func TestDeleteVolumeWithData(t *testing.T) {
	service := newService(t)
	client := newClient(t)
	ctx := testContext(t)

	for _, bucketType := range []string{backendobs.BucketTypePFS, backendobs.BucketTypeObject} {
		t.Run(bucketType, func(t *testing.T) {
			name := testBucketName(bucketType)
			createBucket(t, service, name, bucketType, gib)

			t.Log("step: write nested objects and an unfinished multipart upload")
			for _, key := range []string{"a.txt", "dir/b.txt", "dir/sub/c.txt", "dir/sub/deeper/d.txt"} {
				putObject(t, client, name, key, "data of "+key)
			}
			initiate := &sdkobs.InitiateMultipartUploadInput{}
			initiate.Bucket, initiate.Key = name, "dir/upload.bin"
			if _, err := client.InitiateMultipartUpload(initiate); err != nil {
				t.Fatalf("initiate multipart upload: %v", err)
			}

			t.Log("step: refuse deleting a bucket with data")
			if err := service.DeleteVolume(ctx, name); !errors.Is(err, backend.ErrVolumeOperationNotSupported) {
				t.Fatalf("DeleteVolume of a bucket with data: %v, want ErrVolumeOperationNotSupported", err)
			}

			t.Log("step: delete the bucket with its data")
			if err := service.DeleteVolumeWithData(ctx, name); err != nil {
				t.Fatalf("DeleteVolumeWithData: %v", err)
			}
			if _, err := service.GetVolume(ctx, name); !errors.Is(err, backend.ErrVolumeNotFound) {
				t.Fatalf("GetVolume after delete: %v, want ErrVolumeNotFound", err)
			}

			t.Log("step: delete the deleted bucket again")
			if err := service.DeleteVolumeWithData(ctx, name); err != nil {
				t.Fatalf("repeated DeleteVolumeWithData: %v", err)
			}
		})
	}
}

func TestPrefixVolumeIsNotDeleted(t *testing.T) {
	service := newService(t)
	name := testBucketName("prefix")
	createBucket(t, service, name, backendobs.BucketTypePFS, gib)

	if err := service.DeleteVolume(testContext(t), name+":dir"); !errors.Is(err, backend.ErrVolumeOperationNotSupported) {
		t.Fatalf("DeleteVolume of a prefix volume: %v, want ErrVolumeOperationNotSupported", err)
	}
	if _, err := service.GetVolume(testContext(t), name); err != nil {
		t.Fatalf("bucket after refusing to delete its prefix: %v", err)
	}
}

// TestPasswordAuthenticationUsesTemporaryKeys lists buckets with temporary keys issued for
// the password credentials.
func TestPasswordAuthenticationUsesTemporaryKeys(t *testing.T) {
	t.Setenv("OS_ACCESS_KEY", "")
	t.Setenv("OS_SECRET_KEY", "")
	t.Setenv("OS_SECURITY_TOKEN", "")
	cfg := loadConfig(t)

	t.Log("step: list buckets with temporary keys issued for the password credentials")
	listBuckets(t, newClientFor(t, cfg))

	t.Log("step: print the keys for the FUSE client")
	var out bytes.Buffer
	if err := obs.WriteCredentials(&out); err != nil {
		t.Fatalf("WriteCredentials: %v", err)
	}
	var creds struct{ AccessKeyId, SecretAccessKey, SessionToken, Expiration string }
	if err := json.Unmarshal(out.Bytes(), &creds); err != nil {
		t.Fatalf("decode credentials: %v", err)
	}
	if creds.AccessKeyId == "" || creds.SecretAccessKey == "" || creds.SessionToken == "" || creds.Expiration == "" {
		t.Fatal("credentials miss temporary keys or their expiration")
	}
}

// TestAccessKeyAuthenticationWithoutPassword lists buckets with OS_ACCESS_KEY and
// OS_SECRET_KEY, or with keys issued here when they are unset. The service gets no password.
func TestAccessKeyAuthenticationWithoutPassword(t *testing.T) {
	cfg := loadConfig(t)
	if cfg.AccessKey == "" {
		t.Log("step: issue temporary access keys")
		source, err := accesskeys.NewSource(cfg, accesskeys.AuthOptions(cfg))
		if err != nil {
			t.Fatalf("NewSource: %v", err)
		}
		keys, err := source.Keys()
		if err != nil {
			t.Fatalf("issue temporary access keys: %v", err)
		}
		cfg.AccessKey, cfg.SecretKey, cfg.SecurityToken = keys.AccessKey, keys.SecretKey, keys.SecurityToken
	}
	for key, value := range map[string]string{
		"OS_ACCESS_KEY": cfg.AccessKey, "OS_SECRET_KEY": cfg.SecretKey, "OS_SECURITY_TOKEN": cfg.SecurityToken,
		"OS_AUTH_URL": "", "OS_USERNAME": "", "OS_PASSWORD": "", "OS_PROJECT_ID": "", "OS_PROJECT_NAME": "",
	} {
		t.Setenv(key, value)
	}

	t.Log("step: list buckets with access keys only")
	listBuckets(t, newClient(t))
}

func listBuckets(t *testing.T, client *sdkobs.ObsClient) {
	t.Helper()

	if _, err := client.ListBuckets(&sdkobs.ListBucketsInput{}); err != nil {
		t.Fatalf("list buckets: %v", err)
	}
}
