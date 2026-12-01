package obs

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"

	"t-cloud-public-csi-driver/internal/backend"
	"t-cloud-public-csi-driver/internal/config"
)

func TestBucketName(t *testing.T) {
	if got := BucketName("pvc-0a1b2c3d-1111-2222-3333-444455556666"); got != "pvc-0a1b2c3d-1111-2222-3333-444455556666" {
		t.Fatalf("valid name changed to %q", got)
	}
	hashed := BucketName("My_Volume")
	if !strings.HasPrefix(hashed, hashedNamePrefix) || len(hashed) != len(hashedNamePrefix)+40 || !bucketNamePattern.MatchString(hashed) {
		t.Fatalf("hashed name %q is not a valid bucket name", hashed)
	}
	if BucketName("My_Volume") != hashed {
		t.Fatal("hashed name is not stable")
	}
}

func TestParseVolumeID(t *testing.T) {
	tests := []struct {
		id, bucket, prefix string
		wantErr            bool
	}{
		{id: "my-bucket", bucket: "my-bucket"},
		{id: "my-bucket:data/app", bucket: "my-bucket", prefix: "data/app"},
		{id: "my-bucket:/data/app/", bucket: "my-bucket", prefix: "data/app"},
		{id: "My-Bucket", wantErr: true},
		{id: "my.bucket", wantErr: true},
		{id: "my-bucket:", wantErr: true},
		{id: "my-bucket:a//b", wantErr: true},
		{id: "my-bucket:a/../b", wantErr: true},
	}
	for _, tt := range tests {
		bucket, prefix, err := ParseVolumeID(tt.id)
		if (err != nil) != tt.wantErr {
			t.Fatalf("ParseVolumeID(%q) error = %v, wantErr %v", tt.id, err, tt.wantErr)
		}
		if bucket != tt.bucket || prefix != tt.prefix {
			t.Fatalf("ParseVolumeID(%q) = %q, %q; want %q, %q", tt.id, bucket, prefix, tt.bucket, tt.prefix)
		}
	}
}

func TestBuildCreateVolumeRequest(t *testing.T) {
	d := New("eu-de", "", false)
	req, err := d.BuildCreateVolumeRequest(config.Config{}, &csi.CreateVolumeRequest{
		Name:          "pvc-1",
		CapacityRange: &csi.CapacityRange{RequiredBytes: 1 << 30},
		Parameters:    map[string]string{"bucketType": "pfs", "deleteData": "true", paramFSType: ""},
	})
	if err != nil {
		t.Fatal(err)
	}
	if req.Name != "pvc-1" || req.SizeBytes != 1<<30 || req.VolumeType != BucketTypePFS || !req.DeleteData {
		t.Fatalf("unexpected request %+v", req)
	}

	req, err = d.BuildCreateVolumeRequest(config.Config{}, &csi.CreateVolumeRequest{Name: "pvc-1"})
	if err != nil || req.VolumeType != BucketTypeObject || req.DeleteData {
		t.Fatalf("defaults = %+v, %v", req, err)
	}

	for _, params := range []map[string]string{
		{"bucketType": "nas"},
		{"deleteData": "yes"},
		{paramFSType: "ext4"},
		{"storageClass": "cold"},
	} {
		if _, err := d.BuildCreateVolumeRequest(config.Config{}, &csi.CreateVolumeRequest{Name: "pvc-1", Parameters: params}); err == nil {
			t.Fatalf("parameters %v accepted", params)
		}
	}
}

func TestFUSEMount(t *testing.T) {
	d := New("eu-de", "", false)
	object := map[string]string{"bucketType": BucketTypeObject}
	mount, err := d.FUSEMount("my-bucket:data", object, []string{"uid=1000", " file-mode=0666 ", "", "enable-perms"}, true)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"geesefs", "-f", "--endpoint", "https://obs.eu-de.otc.t-systems.com", "--region", "eu-de",
		"-o", "allow_other", "-o", "ro", "--uid=1000", "--file-mode=0666", "--enable-perms", "my-bucket:data",
	}
	if !slices.Equal(mount.Command, want) {
		t.Fatalf("command = %q, want %q", mount.Command, want)
	}
	if mount.FSType != FSType || len(mount.SecretEnv) != 3 || !mount.SecretEnv[2].Optional {
		t.Fatalf("unexpected mount %+v", mount)
	}

	custom, err := New("eu-de", "https://obs.vpcep.example", false).FUSEMount("my-bucket", object, nil, false)
	if err != nil || custom.Command[3] != "https://obs.vpcep.example" || slices.Contains(custom.Command, "ro") {
		t.Fatalf("custom endpoint command = %q, %v", custom.Command, err)
	}

	pfs, err := d.FUSEMount("my-bucket", map[string]string{"bucketType": BucketTypePFS}, nil, false)
	if err != nil || !slices.Contains(pfs.Command, "--no-dir-object") || slices.Contains(mount.Command, "--no-dir-object") {
		t.Fatalf("PFS command = %q, %v", pfs.Command, err)
	}
	if _, err := d.FUSEMount("my-bucket", nil, nil, false); !errors.Is(err, backend.ErrVolumeTypeUnknown) {
		t.Fatalf("missing bucket type: %v, want ErrVolumeTypeUnknown", err)
	}
	if _, err := d.FUSEMount("my-bucket", map[string]string{"bucketType": "nas"}, nil, false); err == nil || errors.Is(err, backend.ErrVolumeTypeUnknown) {
		t.Fatalf("invalid bucket type: %v", err)
	}

	for _, flag := range []string{"--uid=1000", "endpoint=http://evil", "region=x", "f", "log-file=/tmp/x", "uid=1 --debug", "no-dir-object"} {
		if _, err := d.FUSEMount("my-bucket", object, []string{flag}, false); err == nil {
			t.Fatalf("mount option %q accepted", flag)
		}
	}
	if _, err := d.FUSEMount("Bad_Bucket", object, nil, false); err == nil {
		t.Fatal("invalid volume ID accepted")
	}
}

func TestFUSEMountPasswordAuth(t *testing.T) {
	mount, err := New("eu-de", "", true).FUSEMount("my-bucket", map[string]string{"bucketType": BucketTypeObject}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(mount.Command) < 4 || mount.Command[0] != "sh" || mount.Command[1] != "-c" || mount.Command[3] != "geesefs" ||
		mount.Command[len(mount.Command)-1] != "my-bucket" {
		t.Fatalf("command = %q", mount.Command)
	}
	script := mount.Command[2]
	for _, part := range []string{"credential_process = /usr/local/bin/tcloud-public-csi-driver obs-credentials", "--profile tcloud", `"$@"`} {
		if !strings.Contains(script, part) {
			t.Fatalf("script %q does not contain %q", script, part)
		}
	}
	keys := map[string]bool{}
	for _, env := range mount.SecretEnv {
		keys[env.Key] = env.Optional
		if strings.HasPrefix(env.Name, "AWS_") {
			t.Fatalf("password mount gets %s", env.Name)
		}
	}
	if len(keys) != 7 || keys["OS_PASSWORD"] || !keys["OS_PROJECT_ID"] {
		t.Fatalf("secret env = %+v", mount.SecretEnv)
	}
}

func TestValidateVolumeCapability(t *testing.T) {
	d := New("eu-de", "", false)
	mode := &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER}
	ok := &csi.VolumeCapability{AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}}, AccessMode: mode}
	if err := d.ValidateVolumeCapability(ok); err != nil {
		t.Fatal(err)
	}
	for _, capability := range []*csi.VolumeCapability{
		{AccessType: &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}}, AccessMode: mode},
		{AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: "ext4"}}, AccessMode: mode},
	} {
		if err := d.ValidateVolumeCapability(capability); err == nil {
			t.Fatalf("capability %v accepted", capability)
		}
	}
}
