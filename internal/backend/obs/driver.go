// Package obs implements the CSI behavior of OBS buckets mounted with geesefs.
package obs

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"

	"t-cloud-public-csi-driver/internal/backend"
	"t-cloud-public-csi-driver/internal/config"
)

const (
	driverName = "csi.obs.tcloudpublic.com"

	// Bucket types: a parallel file system (PFS) or an object bucket.
	BucketTypePFS    = "pfs"
	BucketTypeObject = "object"

	paramBucketType = "bucketType"
	paramFSType     = "csi.storage.k8s.io/fstype"

	contextBucket     = "bucket"
	contextBucketType = "bucketType"

	// FSType is the file system type of geesefs mounts.
	FSType = "fuse.geesefs"

	// hashedNamePrefix starts the bucket name of CSI volume names that are not valid
	// bucket names.
	hashedNamePrefix = "csi-"

	// CredentialsCommand is the subcommand of the driver binary that prints the access keys
	// for geesefs as an AWS credential_process.
	CredentialsCommand = "obs-credentials"
	driverBinary       = "/usr/local/bin/tcloud-public-csi-driver"
	// credentialsProfile is the AWS profile with the credential_process.
	credentialsProfile     = "tcloud"
	credentialsProfilePath = "/tmp/tcloud-obs-profile"

	// prefixSeparator separates the bucket name from the prefix in the volume ID of a
	// static volume, for example "<bucket>:data/app".
	prefixSeparator = ":"
)

// bucketNamePattern accepts names of 3 to 63 lowercase letters, digits and hyphens that start
// and end with a letter or digit. Periods, which bucket names may contain, are not accepted,
// because they break TLS with virtual-hosted-style requests.
var bucketNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`)

// reservedMountFlags are geesefs options that the driver sets or that must not be changed
// through mount options.
var reservedMountFlags = []string{
	"f", "endpoint", "region", "profile", "shared-config", "iam", "iam-header", "iam-flavor", "iam-url",
	"log-file", "no-dir-object", "pprof", "cluster", "cluster-me", "cluster-peer", "grpc-reflection", "help", "h", "version", "v",
}

// mountFlagPattern accepts geesefs options as mount options, without leading dashes, for
// example "uid=1000", "file-mode=0666" or "enable-perms".
var mountFlagPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]*(=\S*)?$`)

// BucketName returns the bucket name of a CSI volume name. Valid names, such as the
// external-provisioner default "pvc-<uuid>", are used as they are; other names are
// replaced by a hash so that retries of the same request use the same name.
func BucketName(volumeName string) string {
	if bucketNamePattern.MatchString(volumeName) {
		return volumeName
	}
	sum := sha256.Sum256([]byte(volumeName))
	return hashedNamePrefix + hex.EncodeToString(sum[:])[:40]
}

// ParseVolumeID splits a volume ID into the bucket name and an optional prefix. Dynamic
// volumes are whole buckets, static volumes may be "<bucket>:<prefix>". The prefix is
// returned without leading and trailing slashes.
func ParseVolumeID(volumeID string) (bucket, prefix string, err error) {
	bucket, rawPrefix, hasPrefix := strings.Cut(volumeID, prefixSeparator)
	if !bucketNamePattern.MatchString(bucket) {
		return "", "", fmt.Errorf("volume ID %q must be an OBS bucket name (3-63 lowercase letters, digits and hyphens), optionally followed by %q and a prefix", volumeID, prefixSeparator)
	}
	if !hasPrefix {
		return bucket, "", nil
	}
	segments := strings.Split(strings.Trim(rawPrefix, "/"), "/")
	if slices.Contains(segments, "..") || slices.Contains(segments, ".") || slices.Contains(segments, "") {
		return "", "", fmt.Errorf("volume ID %q has an invalid prefix %q", volumeID, rawPrefix)
	}
	return bucket, path.Join(segments...), nil
}

// Endpoint returns the OBS endpoint of a region.
func Endpoint(region string) string {
	return "https://obs." + region + ".otc.t-systems.com"
}

type Driver struct {
	region       string
	endpoint     string
	passwordAuth bool
}

// New returns the driver; an empty endpoint selects the public endpoint of the region.
// With passwordAuth, geesefs gets temporary access keys issued for the password credentials
// of the cloud secret instead of its OS_ACCESS_KEY and OS_SECRET_KEY.
func New(region, endpoint string, passwordAuth bool) *Driver {
	if endpoint == "" {
		endpoint = Endpoint(region)
	}
	return &Driver{region: region, endpoint: endpoint, passwordAuth: passwordAuth}
}

func (d *Driver) Name() string {
	return driverName
}

// TopologyKey is empty because buckets are reachable from every node.
func (d *Driver) TopologyKey() string {
	return ""
}

func (d *Driver) ValidateVolumeCapability(capability *csi.VolumeCapability) error {
	if capability == nil {
		return fmt.Errorf("nil capability")
	}
	if capability.GetBlock() != nil {
		return fmt.Errorf("block access type is not supported by OBS")
	}
	mount := capability.GetMount()
	if mount == nil {
		return fmt.Errorf("mount access type is required")
	}
	if fsType := strings.TrimSpace(mount.GetFsType()); fsType != "" {
		return fmt.Errorf("fsType %q is not supported by OBS, leave it empty", fsType)
	}
	if capability.GetAccessMode() == nil {
		return fmt.Errorf("access mode is required")
	}
	if capability.GetAccessMode().GetMode() == csi.VolumeCapability_AccessMode_UNKNOWN {
		return fmt.Errorf("access mode %s is not supported", capability.GetAccessMode().GetMode().String())
	}
	return nil
}

// BuildCreateVolumeRequest uses the requested capacity as the bucket quota.
func (d *Driver) BuildCreateVolumeRequest(_ config.Config, req *csi.CreateVolumeRequest) (backend.CreateVolumeRequest, error) {
	if req.GetName() == "" {
		return backend.CreateVolumeRequest{}, fmt.Errorf("name is required")
	}
	if req.GetVolumeContentSource() != nil {
		return backend.CreateVolumeRequest{}, fmt.Errorf("OBS does not support volume content sources")
	}
	required, limit := req.GetCapacityRange().GetRequiredBytes(), req.GetCapacityRange().GetLimitBytes()
	if required < 0 || limit < 0 {
		return backend.CreateVolumeRequest{}, fmt.Errorf("capacity must not be negative")
	}
	sizeBytes := required
	if sizeBytes == 0 {
		sizeBytes = limit
	}

	createReq := backend.CreateVolumeRequest{
		Name:       BucketName(req.GetName()),
		SizeBytes:  sizeBytes,
		VolumeType: BucketTypeObject,
	}
	for key, value := range req.GetParameters() {
		value = strings.TrimSpace(value)
		switch key {
		case paramBucketType:
			switch value {
			case "", BucketTypeObject:
			case BucketTypePFS:
				createReq.VolumeType = BucketTypePFS
			default:
				return backend.CreateVolumeRequest{}, fmt.Errorf("StorageClass parameter %s=%q must be %q or %q", key, value, BucketTypeObject, BucketTypePFS)
			}
		case backend.DeleteDataKey:
			if value == "" {
				continue
			}
			deleteData, err := strconv.ParseBool(value)
			if err != nil {
				return backend.CreateVolumeRequest{}, fmt.Errorf("StorageClass parameter %s=%q must be true or false", key, value)
			}
			createReq.DeleteData = deleteData
		case paramFSType:
			if value != "" {
				return backend.CreateVolumeRequest{}, fmt.Errorf("StorageClass parameter %s=%q is not supported by OBS, leave it empty", key, value)
			}
		default:
			return backend.CreateVolumeRequest{}, fmt.Errorf("unsupported OBS StorageClass parameter %q", key)
		}
	}
	return createReq, nil
}

func (d *Driver) VolumeContext(vol *backend.Volume) map[string]string {
	volumeContext := map[string]string{contextBucket: vol.Name}
	if vol.VolumeType != "" {
		volumeContext[contextBucketType] = vol.VolumeType
	}
	if vol.DeleteData {
		volumeContext[backend.DeleteDataKey] = "true"
	}
	return volumeContext
}

// FUSEMount runs geesefs in the foreground with the AK/SK of the cloud secret, or with
// temporary keys that geesefs renews through a credential_process. Mount options are
// geesefs options without leading dashes.
func (d *Driver) FUSEMount(volumeID string, volumeContext map[string]string, mountFlags []string, readOnly bool) (backend.FUSEMount, error) {
	bucket, prefix, err := ParseVolumeID(volumeID)
	if err != nil {
		return backend.FUSEMount{}, err
	}
	command := []string{"geesefs", "-f", "--endpoint", d.endpoint, "--region", d.region, "-o", "allow_other"}
	switch bucketType := strings.TrimSpace(volumeContext[contextBucketType]); bucketType {
	case BucketTypeObject:
	case BucketTypePFS:
		// A parallel file system answers a HEAD request of "<file>/" with the file, which
		// geesefs would take for a directory object.
		command = append(command, "--no-dir-object")
	case "":
		return backend.FUSEMount{}, fmt.Errorf("volume %s: %w", volumeID, backend.ErrVolumeTypeUnknown)
	default:
		return backend.FUSEMount{}, fmt.Errorf("volume attribute %s=%q must be %q or %q", contextBucketType, bucketType, BucketTypeObject, BucketTypePFS)
	}
	if readOnly {
		command = append(command, "-o", "ro")
	}
	for _, flag := range mountFlags {
		flag = strings.TrimSpace(flag)
		if flag == "" {
			continue
		}
		if !mountFlagPattern.MatchString(flag) {
			return backend.FUSEMount{}, fmt.Errorf("mount option %q must be a geesefs option without leading dashes, for example uid=1000", flag)
		}
		name, _, _ := strings.Cut(flag, "=")
		if slices.Contains(reservedMountFlags, name) {
			return backend.FUSEMount{}, fmt.Errorf("mount option %q is set by the driver and cannot be changed", flag)
		}
		command = append(command, "--"+flag)
	}
	source := bucket
	if prefix != "" {
		source += ":" + prefix
	}
	command = append(command, source)
	if !d.passwordAuth {
		return backend.FUSEMount{
			Command: command,
			FSType:  FSType,
			SecretEnv: []backend.SecretEnv{
				{Name: "AWS_ACCESS_KEY_ID", Key: "OS_ACCESS_KEY"},
				{Name: "AWS_SECRET_ACCESS_KEY", Key: "OS_SECRET_KEY"},
				{Name: "AWS_SESSION_TOKEN", Key: "OS_SECURITY_TOKEN", Optional: true},
			},
		}, nil
	}
	// The shell writes the profile and runs geesefs with the remaining arguments.
	script := fmt.Sprintf(`printf '[%s]\ncredential_process = %s %s\n' > %s && exec geesefs --shared-config %[4]s --profile %[1]s "$@"`,
		credentialsProfile, driverBinary, CredentialsCommand, credentialsProfilePath)
	secretEnv := make([]backend.SecretEnv, 0, 7)
	for _, key := range []string{"OS_REGION", "OS_AUTH_URL", "OS_USERNAME", "OS_PASSWORD"} {
		secretEnv = append(secretEnv, backend.SecretEnv{Name: key, Key: key})
	}
	for _, key := range []string{"OS_DOMAIN_NAME", "OS_PROJECT_ID", "OS_PROJECT_NAME"} {
		secretEnv = append(secretEnv, backend.SecretEnv{Name: key, Key: key, Optional: true})
	}
	return backend.FUSEMount{
		Command:   append([]string{"sh", "-c", script}, command...),
		FSType:    FSType,
		SecretEnv: secretEnv,
	}, nil
}

func (d *Driver) ControllerCapabilities() []csi.ControllerServiceCapability_RPC_Type {
	return []csi.ControllerServiceCapability_RPC_Type{
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
		csi.ControllerServiceCapability_RPC_EXPAND_VOLUME,
		csi.ControllerServiceCapability_RPC_GET_VOLUME,
		csi.ControllerServiceCapability_RPC_VOLUME_CONDITION,
	}
}

func (d *Driver) NodeCapabilities() []csi.NodeServiceCapability_RPC_Type {
	return []csi.NodeServiceCapability_RPC_Type{
		csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME,
		csi.NodeServiceCapability_RPC_GET_VOLUME_STATS,
	}
}
