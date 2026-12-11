package backend

import (
	"context"
	"errors"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"

	"t-cloud-public-csi-driver/internal/config"
)

// ErrVolumeAlreadyExists is wrapped by Service.CreateVolume when a volume with the requested
// name exists but does not match the request. The controller reports it as AlreadyExists.
var ErrVolumeAlreadyExists = errors.New("volume already exists with different parameters")

// ErrVolumeNotFound is wrapped by VolumeGetter.GetVolume when the volume does not exist.
var ErrVolumeNotFound = errors.New("volume not found")

// ErrVolumeOperationNotSupported is wrapped when an operation is not possible for the
// given volume, for example deleting a static volume that is only a share subdirectory.
// The controller reports it as FailedPrecondition.
var ErrVolumeOperationNotSupported = errors.New("operation is not supported for this volume")

type Volume struct {
	ID               string
	Name             string
	Status           string
	AvailabilityZone string
	VolumeType       string
	SizeBytes        int64
	Attachments      []Attachment
	// ExportLocation is the network address of a file share, for example host:/path.
	ExportLocation string
	// SFS Turbo file system type, empty for Standard and Performance.
	ExpandType   string
	HPCBandwidth string
	// KMSKeyID is the encryption key of a file share, empty if it is not encrypted.
	KMSKeyID string
	// DeleteData is set for volumes created with CreateVolumeRequest.DeleteData.
	DeleteData bool
	// Condition is the health of the volume, reported with VOLUME_CONDITION.
	Condition VolumeCondition
}

// VolumeCondition describes whether a volume is usable.
type VolumeCondition struct {
	Abnormal bool
	Message  string
}

type Attachment struct {
	ID       string
	ServerID string
	VolumeID string
	Device   string
}

type CreateVolumeRequest struct {
	Name             string
	SizeBytes        int64
	AvailabilityZone string
	VolumeType       string
	Description      string
	Metadata         map[string]string
	SnapshotID       string
	// EVS GPSSD2 performance settings. Throughput is in MiB/s.
	IOPS       int
	Throughput int
	// Network placement and encryption of file shares.
	VPCID           string
	SubnetID        string
	SecurityGroupID string
	KMSKeyID        string
	// SFS Turbo file system type: expand_type (bandwidth or hpc) and hpc_bw.
	ExpandType   string
	HPCBandwidth string
	// DeleteData requests that the data is deleted with the volume, see DataDeleter.
	DeleteData bool
}

type Snapshot struct {
	ID             string
	Name           string
	Description    string
	SourceVolumeID string
	Status         string
	SizeBytes      int64
	CreatedAt      time.Time
	ReadyToUse     bool
}

type ListSnapshotsRequest struct {
	ID             string
	Name           string
	SourceVolumeID string
}

// Service is the cloud API every backend implements.
type Service interface {
	CreateVolume(context.Context, CreateVolumeRequest) (*Volume, error)
	DeleteVolume(context.Context, string) error
	ExpandVolume(context.Context, string, int64) (int64, error)
}

// Attacher is implemented by services whose volumes are attached to nodes
// (ControllerServiceCapability PUBLISH_UNPUBLISH_VOLUME).
type Attacher interface {
	AttachVolume(context.Context, string, string) (*Attachment, error)
	DetachVolume(context.Context, string, string) error
}

// VolumeGetter is implemented by services that can look up a volume by ID
// (ControllerServiceCapability GET_VOLUME). File share backends also use it on the node
// to find the export location of statically provisioned volumes.
type VolumeGetter interface {
	GetVolume(context.Context, string) (*Volume, error)
}

// Snapshotter is implemented by services that support volume snapshots
// (ControllerServiceCapability CREATE_DELETE_SNAPSHOT).
type Snapshotter interface {
	CreateSnapshot(context.Context, string, string) (*Snapshot, error)
	DeleteSnapshot(context.Context, string) error
	GetSnapshot(context.Context, string) (*Snapshot, error)
	ListSnapshots(context.Context, ListSnapshotsRequest) ([]*Snapshot, error)
}

// DataDeleter is implemented by services that can delete volumes together with their
// data. Service.DeleteVolume refuses to delete volumes that contain data. The controller
// calls DeleteVolumeWithData instead when the PersistentVolume of the volume requests it
// (DeleteDataKey).
type DataDeleter interface {
	DeleteVolumeWithData(context.Context, string) error
}

// DeleteDataKey is the volume context key that requests DataDeleter.DeleteVolumeWithData.
// The PersistentVolume annotation "<driver name>/delete-data" takes precedence.
const DeleteDataKey = "deleteData"

// DeleteDataAnnotation returns the PersistentVolume annotation that requests or refuses
// DataDeleter.DeleteVolumeWithData.
func DeleteDataAnnotation(driverName string) string {
	return driverName + "/delete-data"
}

// VolumeUsage is the usage of a volume as reported by the cloud. TotalBytes is 0 if the
// volume has no size limit.
type VolumeUsage struct {
	TotalBytes int64
	UsedBytes  int64
	Objects    int64
}

// UsageGetter is implemented by services whose node plugin reports volume usage from the
// cloud, because the mounted file system does not know it (NodeGetVolumeStats).
type UsageGetter interface {
	VolumeUsage(context.Context, string) (VolumeUsage, error)
}

// Driver describes the CSI behavior of a backend. Every backend must implement
// exactly one of BlockDriver, FileShareDriver or FUSEDriver.
type Driver interface {
	Name() string
	// TopologyKey returns the node label used for volume topology. An empty key
	// means volumes are reachable from every node and no topology is reported.
	TopologyKey() string
	ValidateVolumeCapability(*csi.VolumeCapability) error
	BuildCreateVolumeRequest(config.Config, *csi.CreateVolumeRequest) (CreateVolumeRequest, error)
	VolumeContext(*Volume) map[string]string
	ControllerCapabilities() []csi.ControllerServiceCapability_RPC_Type
	NodeCapabilities() []csi.NodeServiceCapability_RPC_Type
}

// BlockDriver is implemented by backends whose volumes are attached to nodes as
// block devices, then formatted and mounted by the node plugin.
type BlockDriver interface {
	Driver
	DevicePathKey() string
	PublishContext(*Attachment) map[string]string
}

// FileShareDriver is implemented by backends whose volumes are network file shares
// mounted directly by the node plugin, without attach, formatting, or resize.
type FileShareDriver interface {
	Driver
	// ShareMount wraps ErrExportLocationUnknown when the volume context has no export
	// location (statically provisioned volumes); the node then looks the volume up with
	// VolumeGetter and retries with the volume context of the found volume.
	ShareMount(volumeID string, volumeContext map[string]string) (ShareMount, error)
}

// ErrExportLocationUnknown is wrapped by FileShareDriver.ShareMount, see there.
var ErrExportLocationUnknown = errors.New("export location is not in the volume context")

// ShareMount describes how a node mounts a file share.
type ShareMount struct {
	Source  string
	FSType  string
	Options []string
}

// FUSEDriver is implemented by backends whose volumes are mounted by a FUSE client. The
// node plugin runs the client in a mounter pod on the node, so that mounts survive
// restarts of the node plugin.
type FUSEDriver interface {
	Driver
	// FUSEMount returns the client command for a volume; the node appends the mount point.
	// mountFlags are the mount options of the volume. It wraps ErrVolumeTypeUnknown when
	// the command depends on a volume type that is not in the volume context (statically
	// provisioned volumes); the node then looks the volume up with VolumeGetter and
	// retries with the volume context of the found volume.
	FUSEMount(volumeID string, volumeContext map[string]string, mountFlags []string, readOnly bool) (FUSEMount, error)
}

// ErrVolumeTypeUnknown is wrapped by FUSEDriver.FUSEMount, see there.
var ErrVolumeTypeUnknown = errors.New("volume type is not in the volume context")

// FUSEMount describes the FUSE client process of a volume.
type FUSEMount struct {
	Command []string
	// FSType is the file system type of the mount in /proc/self/mountinfo, for example
	// fuse.geesefs.
	FSType string
	// SecretEnv are environment variables of the client set from keys of the driver
	// cloud secret.
	SecretEnv []SecretEnv
}

// SecretEnv is an environment variable set from a key of the driver cloud secret.
type SecretEnv struct {
	Name     string
	Key      string
	Optional bool
}
