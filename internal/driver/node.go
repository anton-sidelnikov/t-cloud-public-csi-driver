package driver

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"strings"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"t-cloud-public-csi-driver/internal/backend"
	"t-cloud-public-csi-driver/internal/config"
)

type nodeServer struct {
	csi.UnimplementedNodeServer
	cfg            config.Config
	driver         backend.Driver
	volumeGetter   backend.VolumeGetter
	usageGetter    backend.UsageGetter
	nodeIDResolver nodeIDResolver
	zoneResolver   nodeZoneResolver
	deviceResolver devicePathResolver
	logger         *slog.Logger
	mounter        nodeMounter
	deviceManager  nodeDeviceManager
	statter        volumeStatter
	fuse           fuseMounter
}

func newNodeServer(cfg config.Config, driver backend.Driver, service backend.Service) *nodeServer {
	runner := &execRunner{}
	getter, _ := service.(backend.VolumeGetter)
	usage, _ := service.(backend.UsageGetter)
	s := &nodeServer{
		cfg:            cfg,
		driver:         driver,
		volumeGetter:   getter,
		usageGetter:    usage,
		nodeIDResolver: newNodeIDResolver(cfg),
		zoneResolver:   newNodeZoneResolver(cfg),
		deviceResolver: newDevicePathResolver(cfg),
		logger:         slog.Default().With("component", "node", "backend", cfg.Backend),
		mounter:        &osMounter{},
		deviceManager:  newFilesystemManager(runner),
		statter:        osVolumeStatter{},
	}
	if _, ok := driver.(backend.FUSEDriver); ok && cfg.Mode == config.ModeNode {
		fuse, err := newPodFUSEMounter(cfg, s.mounter)
		if err != nil {
			s.logger.Error("FUSE volumes cannot be mounted", "error", err)
		} else {
			s.fuse = fuse
		}
	}
	return s
}

func (s *nodeServer) NodeStageVolume(ctx context.Context, req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume_id is required")
	}
	if req.GetStagingTargetPath() == "" {
		return nil, status.Error(codes.InvalidArgument, "staging_target_path is required")
	}
	if err := s.driver.ValidateVolumeCapability(req.GetVolumeCapability()); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "volume_capability: %v", err)
	}
	if shareDriver, ok := s.driver.(backend.FileShareDriver); ok {
		return s.stageFileShare(ctx, shareDriver, req)
	}
	if fuseDriver, ok := s.driver.(backend.FUSEDriver); ok {
		return s.stageFUSE(ctx, fuseDriver, req)
	}
	if req.GetVolumeCapability().GetBlock() != nil {
		return &csi.NodeStageVolumeResponse{}, nil
	}

	blockDriver, err := s.blockDriver()
	if err != nil {
		return nil, err
	}
	devicePath := req.GetPublishContext()[blockDriver.DevicePathKey()]
	if devicePath == "" {
		return nil, status.Errorf(codes.InvalidArgument, "publish_context.%s is required", blockDriver.DevicePathKey())
	}
	devicePath, err = s.deviceResolver.ResolveDevicePath(ctx, req.GetVolumeId(), devicePath)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "resolve device path: %v", err)
	}
	s.loggerOrDefault().Info("resolved staging device path", "volume_id", req.GetVolumeId(), "reported_path", req.GetPublishContext()[blockDriver.DevicePathKey()], "resolved_path", devicePath)

	stagingPath := req.GetStagingTargetPath()
	if err := s.mounter.EnsureDir(stagingPath); err != nil {
		return nil, status.Errorf(codes.Internal, "ensure staging path: %v", err)
	}

	mounted, err := s.mounter.IsMounted(stagingPath)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "check staging mount: %v", err)
	}
	if mounted {
		return &csi.NodeStageVolumeResponse{}, nil
	}

	fsType := defaultFSType(req.GetVolumeCapability().GetMount().GetFsType())
	if err := s.deviceManager.EnsureFormatted(ctx, devicePath, fsType); err != nil {
		return nil, status.Errorf(codes.Internal, "ensure filesystem: %v", err)
	}

	if err := s.mounter.Mount(ctx, devicePath, stagingPath, fsType, mountOptions(false, req.GetVolumeCapability().GetMount().GetMountFlags())); err != nil {
		return nil, status.Errorf(codes.Internal, "mount staged volume: %v", err)
	}

	return &csi.NodeStageVolumeResponse{}, nil
}

func (s *nodeServer) NodeUnstageVolume(ctx context.Context, req *csi.NodeUnstageVolumeRequest) (*csi.NodeUnstageVolumeResponse, error) {
	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume_id is required")
	}
	if req.GetStagingTargetPath() == "" {
		return nil, status.Error(codes.InvalidArgument, "staging_target_path is required")
	}

	if _, ok := s.driver.(backend.FUSEDriver); ok {
		if s.fuse == nil {
			return nil, status.Error(codes.FailedPrecondition, "the node plugin cannot run FUSE clients, see its log")
		}
		if err := s.fuse.Unmount(ctx, req.GetStagingTargetPath()); err != nil {
			return nil, status.Errorf(codes.Internal, "stop FUSE client: %v", err)
		}
	}
	if err := s.unpublishPath(ctx, req.GetStagingTargetPath()); err != nil {
		return nil, err
	}

	return &csi.NodeUnstageVolumeResponse{}, nil
}

func (s *nodeServer) NodePublishVolume(ctx context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume_id is required")
	}
	if req.GetTargetPath() == "" {
		return nil, status.Error(codes.InvalidArgument, "target_path is required")
	}
	if err := s.driver.ValidateVolumeCapability(req.GetVolumeCapability()); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "volume_capability: %v", err)
	}

	targetPath := req.GetTargetPath()
	mounted, err := s.mounter.IsMounted(targetPath)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "check target mount: %v", err)
	}
	if mounted {
		return &csi.NodePublishVolumeResponse{}, nil
	}

	if req.GetVolumeCapability().GetBlock() != nil {
		blockDriver, err := s.blockDriver()
		if err != nil {
			return nil, err
		}
		devicePath := req.GetPublishContext()[blockDriver.DevicePathKey()]
		if devicePath == "" {
			return nil, status.Errorf(codes.InvalidArgument, "publish_context.%s is required", blockDriver.DevicePathKey())
		}
		reportedPath := devicePath
		devicePath, err = s.deviceResolver.ResolveDevicePath(ctx, req.GetVolumeId(), devicePath)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "resolve device path: %v", err)
		}
		s.loggerOrDefault().Info("resolved block device path", "volume_id", req.GetVolumeId(), "target_path", targetPath, "reported_path", reportedPath, "resolved_path", devicePath)
		if err := s.mounter.EnsureFile(targetPath); err != nil {
			return nil, status.Errorf(codes.Internal, "ensure block target: %v", err)
		}
		if err := s.mounter.Mount(ctx, devicePath, targetPath, "", mountOptions(req.GetReadonly(), nil, "bind")); err != nil {
			return nil, status.Errorf(codes.Internal, "bind mount block device: %v", err)
		}
		return &csi.NodePublishVolumeResponse{}, nil
	}

	if req.GetStagingTargetPath() == "" {
		return nil, status.Error(codes.InvalidArgument, "staging_target_path is required for filesystem volumes")
	}
	if fuseDriver, ok := s.driver.(backend.FUSEDriver); ok {
		// Kubelet does not stage a volume again when its FUSE client is gone, for example
		// after the mounter pod was deleted, so the client is started here if needed.
		if _, err := s.stageFUSE(ctx, fuseDriver, &csi.NodeStageVolumeRequest{
			VolumeId:          req.GetVolumeId(),
			StagingTargetPath: req.GetStagingTargetPath(),
			VolumeCapability:  req.GetVolumeCapability(),
			VolumeContext:     req.GetVolumeContext(),
		}); err != nil {
			return nil, err
		}
	}
	if err := s.mounter.EnsureDir(targetPath); err != nil {
		return nil, status.Errorf(codes.Internal, "ensure target path: %v", err)
	}

	if err := s.mounter.Mount(ctx, req.GetStagingTargetPath(), targetPath, "", mountOptions(req.GetReadonly(), req.GetVolumeCapability().GetMount().GetMountFlags(), "bind")); err != nil {
		return nil, status.Errorf(codes.Internal, "bind mount staged volume: %v", err)
	}

	return &csi.NodePublishVolumeResponse{}, nil
}

func (s *nodeServer) NodeUnpublishVolume(ctx context.Context, req *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume_id is required")
	}
	if req.GetTargetPath() == "" {
		return nil, status.Error(codes.InvalidArgument, "target_path is required")
	}

	if err := s.unpublishPath(ctx, req.GetTargetPath()); err != nil {
		return nil, err
	}

	return &csi.NodeUnpublishVolumeResponse{}, nil
}

func (s *nodeServer) NodeGetInfo(ctx context.Context, _ *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	nodeID, err := s.nodeIDResolver.Resolve()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "resolve node instance id: %v", err)
	}
	resp := &csi.NodeGetInfoResponse{NodeId: nodeID}
	// File shares are not attached to the instance, so the EVS attachment limit does not apply.
	if _, ok := s.driver.(backend.BlockDriver); ok {
		resp.MaxVolumesPerNode = s.cfg.MaxVolumesPerNode
	}

	topologyKey := s.driver.TopologyKey()
	if topologyKey == "" {
		s.loggerOrDefault().Info("resolved node id", "node_id", nodeID)
		return resp, nil
	}

	zone := s.cfg.AvailabilityZone
	if s.zoneResolver != nil {
		zone, err = s.zoneResolver.Resolve(ctx)
		if err != nil {
			return nil, status.Errorf(codes.Unavailable, "resolve node availability zone: %v", err)
		}
	}
	s.loggerOrDefault().Info("resolved node id", "node_id", nodeID, "topology_key", topologyKey, "availability_zone", zone)
	resp.AccessibleTopology = &csi.Topology{Segments: map[string]string{topologyKey: zone}}

	return resp, nil
}

func (s *nodeServer) loggerOrDefault() *slog.Logger {
	if s.logger != nil {
		return s.logger
	}
	return slog.Default().With("component", "node")
}

func (s *nodeServer) NodeGetCapabilities(context.Context, *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	return &csi.NodeGetCapabilitiesResponse{
		Capabilities: nodeCapabilities(s.driver.NodeCapabilities()),
	}, nil
}

func (s *nodeServer) NodeExpandVolume(ctx context.Context, req *csi.NodeExpandVolumeRequest) (*csi.NodeExpandVolumeResponse, error) {
	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume_id is required")
	}
	if req.GetCapacityRange() == nil || req.GetCapacityRange().GetRequiredBytes() <= 0 {
		return nil, status.Error(codes.InvalidArgument, "required capacity must be set")
	}
	if err := s.driver.ValidateVolumeCapability(req.GetVolumeCapability()); err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "volume_capability: %v", err)
	}
	if _, ok := s.driver.(backend.BlockDriver); !ok {
		return nil, status.Error(codes.Unimplemented, "file shares are expanded by the controller only")
	}
	if req.GetVolumeCapability().GetBlock() != nil {
		return &csi.NodeExpandVolumeResponse{CapacityBytes: req.GetCapacityRange().GetRequiredBytes()}, nil
	}

	volumePath := req.GetVolumePath()
	if volumePath == "" {
		volumePath = req.GetStagingTargetPath()
	}
	if volumePath == "" {
		return nil, status.Error(codes.InvalidArgument, "volume_path or staging_target_path is required")
	}

	fsType := defaultFSType(req.GetVolumeCapability().GetMount().GetFsType())
	if err := s.deviceManager.Resize(ctx, volumePath, fsType); err != nil {
		return nil, status.Errorf(codes.Internal, "resize filesystem: %v", err)
	}

	return &csi.NodeExpandVolumeResponse{CapacityBytes: req.GetCapacityRange().GetRequiredBytes()}, nil
}

// stageFileShare mounts the network share at the staging path. Pods then bind mount
// the staging path in NodePublishVolume, like filesystem block volumes.
func (s *nodeServer) stageFileShare(ctx context.Context, shareDriver backend.FileShareDriver, req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	if req.GetVolumeCapability().GetBlock() != nil {
		return nil, status.Error(codes.InvalidArgument, "file shares do not support block access")
	}

	share, err := shareDriver.ShareMount(req.GetVolumeId(), req.GetVolumeContext())
	if errors.Is(err, backend.ErrExportLocationUnknown) && s.volumeGetter != nil {
		share, err = s.lookUpShareMount(ctx, shareDriver, req)
	}
	if err != nil {
		if _, ok := status.FromError(err); ok {
			return nil, err
		}
		return nil, status.Errorf(codes.InvalidArgument, "file share mount: %v", err)
	}

	stagingPath := req.GetStagingTargetPath()
	if err := s.mounter.EnsureDir(stagingPath); err != nil {
		return nil, status.Errorf(codes.Internal, "ensure staging path: %v", err)
	}
	mounted, err := s.mounter.IsMounted(stagingPath)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "check staging mount: %v", err)
	}
	if mounted {
		return &csi.NodeStageVolumeResponse{}, nil
	}

	options := mountOptions(false, req.GetVolumeCapability().GetMount().GetMountFlags(), share.Options...)
	s.loggerOrDefault().Info("mounting file share", "volume_id", req.GetVolumeId(), "source", share.Source, "fs_type", share.FSType, "staging_path", stagingPath, "options", options)
	if err := s.mounter.Mount(ctx, share.Source, stagingPath, share.FSType, options); err != nil {
		return nil, status.Errorf(codes.Internal, "mount file share: %v", err)
	}

	return &csi.NodeStageVolumeResponse{}, nil
}

// stageFUSE runs the FUSE client of the volume with the staging path as mount point. Pods
// then bind mount the staging path in NodePublishVolume.
func (s *nodeServer) stageFUSE(ctx context.Context, fuseDriver backend.FUSEDriver, req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	if s.fuse == nil {
		return nil, status.Error(codes.FailedPrecondition, "the node plugin cannot run FUSE clients, see its log")
	}
	readOnly := false
	switch req.GetVolumeCapability().GetAccessMode().GetMode() {
	case csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY, csi.VolumeCapability_AccessMode_MULTI_NODE_READER_ONLY:
		readOnly = true
	}
	mountFlags := req.GetVolumeCapability().GetMount().GetMountFlags()
	mount, err := fuseDriver.FUSEMount(req.GetVolumeId(), req.GetVolumeContext(), mountFlags, readOnly)
	if errors.Is(err, backend.ErrVolumeTypeUnknown) && s.volumeGetter != nil {
		var volumeContext map[string]string
		volumeContext, err = s.lookUpVolumeContext(ctx, fuseDriver, req)
		if err != nil {
			return nil, err
		}
		mount, err = fuseDriver.FUSEMount(req.GetVolumeId(), volumeContext, mountFlags, readOnly)
	}
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "FUSE mount: %v", err)
	}
	stagingPath := req.GetStagingTargetPath()
	if err := s.mounter.EnsureDir(stagingPath); err != nil {
		return nil, status.Errorf(codes.Internal, "ensure staging path: %v", err)
	}
	s.loggerOrDefault().Info("mounting FUSE volume", "volume_id", req.GetVolumeId(), "staging_path", stagingPath, "read_only", readOnly)
	if err := s.fuse.Mount(ctx, req.GetVolumeId(), stagingPath, mount); err != nil {
		return nil, status.Errorf(codes.Internal, "mount FUSE volume: %v", err)
	}
	return &csi.NodeStageVolumeResponse{}, nil
}

// lookUpShareMount completes the volume context of a statically provisioned file share.
func (s *nodeServer) lookUpShareMount(ctx context.Context, shareDriver backend.FileShareDriver, req *csi.NodeStageVolumeRequest) (backend.ShareMount, error) {
	volumeContext, err := s.lookUpVolumeContext(ctx, shareDriver, req)
	if err != nil {
		return backend.ShareMount{}, err
	}
	return shareDriver.ShareMount(req.GetVolumeId(), volumeContext)
}

// lookUpVolumeContext completes the volume context of a statically provisioned volume with
// the context of the volume as reported by the cloud.
func (s *nodeServer) lookUpVolumeContext(ctx context.Context, driver backend.Driver, req *csi.NodeStageVolumeRequest) (map[string]string, error) {
	vol, err := s.volumeGetter.GetVolume(ctx, req.GetVolumeId())
	if errors.Is(err, backend.ErrVolumeNotFound) {
		return nil, status.Errorf(codes.NotFound, "look up volume: %v", err)
	}
	if err != nil {
		return nil, status.Errorf(codes.Internal, "look up volume: %v", err)
	}
	volumeContext := maps.Clone(req.GetVolumeContext())
	if volumeContext == nil {
		volumeContext = map[string]string{}
	}
	for key, value := range driver.VolumeContext(vol) {
		if strings.TrimSpace(volumeContext[key]) == "" {
			volumeContext[key] = value
		}
	}
	s.loggerOrDefault().Info("looked up volume context", "volume_id", req.GetVolumeId())
	return volumeContext, nil
}

func (s *nodeServer) blockDriver() (backend.BlockDriver, error) {
	blockDriver, ok := s.driver.(backend.BlockDriver)
	if !ok {
		return nil, status.Errorf(codes.Internal, "backend %s does not provide block devices", s.driver.Name())
	}
	return blockDriver, nil
}

func (s *nodeServer) unpublishPath(ctx context.Context, targetPath string) error {
	mounted, err := s.mounter.IsMounted(targetPath)
	if err != nil {
		return status.Errorf(codes.Internal, "check mount state: %v", err)
	}
	if mounted {
		s.loggerOrDefault().Info("unmounting volume path", "path", targetPath)
		if err := s.mounter.Unmount(ctx, targetPath); err != nil {
			return status.Errorf(codes.Internal, "unmount target: %v", err)
		}
	}
	if err := s.mounter.Remove(targetPath); err != nil {
		return status.Errorf(codes.Internal, "remove target path: %v", err)
	}
	return nil
}

func nodeCapability(cap csi.NodeServiceCapability_RPC_Type) *csi.NodeServiceCapability {
	return &csi.NodeServiceCapability{
		Type: &csi.NodeServiceCapability_Rpc{
			Rpc: &csi.NodeServiceCapability_RPC{Type: cap},
		},
	}
}

func nodeCapabilities(caps []csi.NodeServiceCapability_RPC_Type) []*csi.NodeServiceCapability {
	result := make([]*csi.NodeServiceCapability, 0, len(caps))
	for _, c := range caps {
		result = append(result, nodeCapability(c))
	}
	return result
}
