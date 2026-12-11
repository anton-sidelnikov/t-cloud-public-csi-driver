package evs

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"

	"t-cloud-public-csi-driver/internal/backend"
	"t-cloud-public-csi-driver/internal/config"
)

const (
	driverName  = "csi.evs.tcloudpublic.com"
	topologyKey = "topology.evs.tcloudpublic.com/zone"
	deviceKey   = "devicePath"

	paramAvailabilityZone = "availabilityZone"
	paramDescription      = "description"
	paramFSType           = "csi.storage.k8s.io/fstype"
	paramIOPS             = "iops"
	paramKMSKeyID         = "kmsKeyId"
	paramMetadataPrefix   = "metadata."
	paramThroughput       = "throughput"
	paramVolumeType       = "volumeType"

	VolumeTypeGPSSD2 = "GPSSD2"

	// MetadataEncrypted and MetadataCMKID are the EVS metadata keys that enable encryption.
	MetadataEncrypted = "__system__encrypted"
	MetadataCMKID     = "__system__cmkid"
)

var kmsKeyIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

type Driver struct{}

func New() *Driver {
	return &Driver{}
}

func (d *Driver) Name() string {
	return driverName
}

func (d *Driver) TopologyKey() string {
	return topologyKey
}

func (d *Driver) DevicePathKey() string {
	return deviceKey
}

func (d *Driver) ValidateVolumeCapability(capability *csi.VolumeCapability) error {
	if capability == nil {
		return fmt.Errorf("nil capability")
	}
	if capability.GetBlock() == nil && capability.GetMount() == nil {
		return fmt.Errorf("either block or mount access type is required")
	}
	if capability.GetAccessMode() == nil {
		return fmt.Errorf("access mode is required")
	}

	switch capability.GetAccessMode().GetMode() {
	case csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER,
		csi.VolumeCapability_AccessMode_SINGLE_NODE_SINGLE_WRITER,
		csi.VolumeCapability_AccessMode_SINGLE_NODE_MULTI_WRITER:
		return nil
	default:
		return fmt.Errorf("access mode %s is not supported", capability.GetAccessMode().GetMode().String())
	}
}

func (d *Driver) BuildCreateVolumeRequest(cfg config.Config, req *csi.CreateVolumeRequest) (backend.CreateVolumeRequest, error) {
	if req.GetName() == "" {
		return backend.CreateVolumeRequest{}, fmt.Errorf("name is required")
	}
	if req.GetCapacityRange() == nil || req.GetCapacityRange().GetRequiredBytes() <= 0 {
		return backend.CreateVolumeRequest{}, fmt.Errorf("required capacity must be set")
	}

	params, err := validateAndNormalizeParameters(req.GetParameters())
	if err != nil {
		return backend.CreateVolumeRequest{}, err
	}

	volumeType := params[paramVolumeType]
	if strings.EqualFold(volumeType, VolumeTypeGPSSD2) {
		volumeType = VolumeTypeGPSSD2
	}
	iops, err := performanceParameter(params, paramIOPS, volumeType)
	if err != nil {
		return backend.CreateVolumeRequest{}, err
	}
	throughput, err := performanceParameter(params, paramThroughput, volumeType)
	if err != nil {
		return backend.CreateVolumeRequest{}, err
	}

	zone, err := selectAvailabilityZone(params[paramAvailabilityZone], req.GetAccessibilityRequirements(), cfg.AvailabilityZone)
	if err != nil {
		return backend.CreateVolumeRequest{}, err
	}

	kmsKeyID := strings.ToLower(params[paramKMSKeyID])
	if kmsKeyID != "" && !kmsKeyIDPattern.MatchString(kmsKeyID) {
		return backend.CreateVolumeRequest{}, fmt.Errorf("StorageClass parameter %s=%q must be a KMS key ID (UUID)", paramKMSKeyID, params[paramKMSKeyID])
	}
	metadata := volumeMetadata(params)
	if kmsKeyID != "" {
		for _, key := range []string{MetadataEncrypted, MetadataCMKID} {
			if _, ok := metadata[key]; ok {
				return backend.CreateVolumeRequest{}, fmt.Errorf("StorageClass parameter %s%s conflicts with %s", paramMetadataPrefix, key, paramKMSKeyID)
			}
		}
	}

	return backend.CreateVolumeRequest{
		Name:             req.GetName(),
		SizeBytes:        req.GetCapacityRange().GetRequiredBytes(),
		AvailabilityZone: zone,
		VolumeType:       volumeType,
		IOPS:             iops,
		Throughput:       throughput,
		Description:      params[paramDescription],
		Metadata:         metadata,
		SnapshotID:       snapshotSourceID(req),
		KMSKeyID:         kmsKeyID,
	}, nil
}

func (d *Driver) VolumeContext(vol *backend.Volume) map[string]string {
	volumeContext := map[string]string{
		"name":             vol.Name,
		"availabilityZone": vol.AvailabilityZone,
		"volumeType":       vol.VolumeType,
		"status":           vol.Status,
	}
	if vol.KMSKeyID != "" {
		volumeContext[paramKMSKeyID] = vol.KMSKeyID
	}
	return volumeContext
}

func (d *Driver) PublishContext(attachment *backend.Attachment) map[string]string {
	return map[string]string{
		"attachmentID": attachment.ID,
		deviceKey:      attachment.Device,
		"nodeID":       attachment.ServerID,
		"volumeID":     attachment.VolumeID,
	}
}

func (d *Driver) ControllerCapabilities() []csi.ControllerServiceCapability_RPC_Type {
	return []csi.ControllerServiceCapability_RPC_Type{
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
		csi.ControllerServiceCapability_RPC_PUBLISH_UNPUBLISH_VOLUME,
		csi.ControllerServiceCapability_RPC_EXPAND_VOLUME,
		csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT,
		csi.ControllerServiceCapability_RPC_LIST_SNAPSHOTS,
	}
}

func (d *Driver) NodeCapabilities() []csi.NodeServiceCapability_RPC_Type {
	return []csi.NodeServiceCapability_RPC_Type{
		csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME,
		csi.NodeServiceCapability_RPC_EXPAND_VOLUME,
	}
}

// selectAvailabilityZone picks the volume AZ: an explicit StorageClass parameter, then the
// scheduler's preferred and requisite topology, then OS_AVAILABILITY_ZONE.
func selectAvailabilityZone(param string, requirements *csi.TopologyRequirement, fallback string) (string, error) {
	requisite := topologyZones(requirements.GetRequisite())
	if param != "" {
		if len(requisite) > 0 && !slices.Contains(requisite, param) {
			return "", fmt.Errorf("StorageClass parameter %s=%q is not in the accessible topology %v", paramAvailabilityZone, param, requisite)
		}
		return param, nil
	}
	if preferred := topologyZones(requirements.GetPreferred()); len(preferred) > 0 {
		return preferred[0], nil
	}
	if len(requisite) > 0 {
		return requisite[0], nil
	}
	return fallback, nil
}

func topologyZones(topologies []*csi.Topology) []string {
	zones := make([]string, 0, len(topologies))
	for _, topology := range topologies {
		if zone := strings.TrimSpace(topology.GetSegments()[topologyKey]); zone != "" && !slices.Contains(zones, zone) {
			zones = append(zones, zone)
		}
	}
	return zones
}

func validateAndNormalizeParameters(params map[string]string) (map[string]string, error) {
	normalized := make(map[string]string, len(params))
	for key, value := range params {
		switch {
		case key == paramAvailabilityZone,
			key == paramDescription,
			key == paramFSType,
			key == paramIOPS,
			key == paramKMSKeyID,
			key == paramThroughput,
			key == paramVolumeType:
			normalized[key] = strings.TrimSpace(value)
		case strings.HasPrefix(key, paramMetadataPrefix):
			metadataKey := strings.TrimPrefix(key, paramMetadataPrefix)
			if metadataKey == "" {
				return nil, fmt.Errorf("metadata parameter %q must include a metadata key after %q", key, paramMetadataPrefix)
			}
			normalized[key] = strings.TrimSpace(value)
		default:
			return nil, fmt.Errorf("unsupported EVS StorageClass parameter %q", key)
		}
	}

	return normalized, nil
}

func performanceParameter(params map[string]string, key, volumeType string) (int, error) {
	value, present := params[key]
	if volumeType != VolumeTypeGPSSD2 {
		if present {
			return 0, fmt.Errorf("StorageClass parameter %s requires volumeType %s", key, VolumeTypeGPSSD2)
		}
		return 0, nil
	}

	number, err := strconv.Atoi(value)
	if err != nil || number <= 0 {
		return 0, fmt.Errorf("StorageClass parameter %s=%q must be a positive integer for volumeType %s", key, value, VolumeTypeGPSSD2)
	}
	return number, nil
}

func volumeMetadata(params map[string]string) map[string]string {
	metadata := make(map[string]string)
	for key, value := range params {
		if !strings.HasPrefix(key, paramMetadataPrefix) {
			continue
		}
		metadataKey := strings.TrimPrefix(key, paramMetadataPrefix)
		metadata[metadataKey] = value
	}

	return metadata
}

func snapshotSourceID(req *csi.CreateVolumeRequest) string {
	if req == nil {
		return ""
	}
	source := req.GetVolumeContentSource()
	if source == nil {
		return ""
	}
	snapshot := source.GetSnapshot()
	if snapshot == nil {
		return ""
	}
	return strings.TrimSpace(snapshot.GetSnapshotId())
}
