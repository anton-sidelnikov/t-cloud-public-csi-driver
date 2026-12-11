package evs

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	golangsdk "github.com/opentelekomcloud/gophertelekomcloud"
	"github.com/opentelekomcloud/gophertelekomcloud/openstack"
	blocksnapshots "github.com/opentelekomcloud/gophertelekomcloud/openstack/blockstorage/v3/snapshots"
	evsvolumes "github.com/opentelekomcloud/gophertelekomcloud/openstack/evs/v3/volumes"

	"t-cloud-public-csi-driver/internal/backend"
	backendevs "t-cloud-public-csi-driver/internal/backend/evs"
	"t-cloud-public-csi-driver/internal/config"
)

const gibibyte int64 = 1024 * 1024 * 1024

func sizeBytesToGiB(sizeBytes int64) int64 {
	sizeGiB := int64(math.Ceil(float64(sizeBytes) / float64(gibibyte)))
	if sizeGiB < 1 {
		sizeGiB = 1
	}

	return sizeGiB
}

type Service struct {
	cfg        config.Config
	blockStore *golangsdk.ServiceClient
	compute    *golangsdk.ServiceClient
	logger     *slog.Logger
}

func NewService(cfg config.Config, authOpts golangsdk.AuthOptions) (*Service, error) {
	provider, err := openstack.AuthenticatedClient(authOpts)
	if err != nil {
		return nil, fmt.Errorf("authenticate against T Cloud Public: %w", err)
	}

	blockStore, err := openstack.NewBlockStorageV3(provider, golangsdk.EndpointOpts{Region: cfg.Region})
	if err != nil {
		return nil, fmt.Errorf("init block storage client: %w", err)
	}

	compute, err := openstack.NewComputeV2(provider, golangsdk.EndpointOpts{Region: cfg.Region})
	if err != nil {
		return nil, fmt.Errorf("init compute client: %w", err)
	}

	return &Service{
		cfg:        cfg,
		blockStore: blockStore,
		compute:    compute,
		logger:     slog.Default().With("component", "evs-service", "region", cfg.Region),
	}, nil
}

func (s *Service) CreateVolume(ctx context.Context, req backend.CreateVolumeRequest) (*backend.Volume, error) {
	logger := s.loggerOrDefault().With("volume_name", req.Name, "availability_zone", req.AvailabilityZone, "volume_type", req.VolumeType, "size_gib", sizeBytesToGiB(req.SizeBytes))
	logger.Info("creating EVS volume")
	metadata := req.Metadata
	// A volume created from a snapshot inherits the encryption of the snapshot's source volume.
	if req.SnapshotID == "" && req.KMSKeyID != "" {
		metadata = maps.Clone(metadata)
		if metadata == nil {
			metadata = map[string]string{}
		}
		metadata[backendevs.MetadataEncrypted] = "1"
		metadata[backendevs.MetadataCMKID] = req.KMSKeyID
	}

	id, err := s.createVolumeID(ctx, req, metadata)
	if err != nil {
		logger.Error("create EVS volume request failed", "error", err)
		return nil, err
	}
	logger = logger.With("volume_id", id)
	logger.Info("waiting for EVS volume to become available")

	volume, err := s.waitForVolumeStatus(ctx, id, "available")
	if err != nil {
		logger.Error("EVS volume did not become available", "error", err)
		return nil, err
	}
	if err := s.checkEncryption(ctx, volume, req.KMSKeyID); err != nil {
		logger.Error("EVS volume is not encrypted with the requested KMS key", "error", err)
		return nil, err
	}
	logger.Info("EVS volume created", "status", volume.Status, "size_bytes", volume.SizeBytes)

	return volume, nil
}

func (s *Service) createVolumeID(ctx context.Context, req backend.CreateVolumeRequest, metadata map[string]string) (string, error) {
	if req.VolumeType == backendevs.VolumeTypeGPSSD2 {
		return s.createGPSSD2Volume(ctx, req, metadata)
	}

	volume := map[string]any{
		"name":              req.Name,
		"size":              sizeBytesToGiB(req.SizeBytes),
		"availability_zone": req.AvailabilityZone,
		"volume_type":       req.VolumeType,
		"description":       req.Description,
		"metadata":          metadata,
	}
	if req.SnapshotID != "" {
		volume["snapshot_id"] = req.SnapshotID
	}
	var resp struct {
		Volume volumePayload `json:"volume"`
	}
	err := s.doJSON(ctx, http.MethodPost, s.blockStore, s.blockStore.ServiceURL("volumes"), map[string]any{"volume": volume}, &resp)
	return resp.Volume.ID, err
}

func (s *Service) createGPSSD2Volume(ctx context.Context, req backend.CreateVolumeRequest, metadata map[string]string) (string, error) {
	opts := evsvolumes.CreateOpts{
		AvailabilityZone: req.AvailabilityZone,
		VolumeType:       req.VolumeType,
		Name:             req.Name,
		Description:      req.Description,
		Size:             int(sizeBytesToGiB(req.SizeBytes)),
		SnapshotID:       req.SnapshotID,
		Metadata:         metadata,
		IOPS:             req.IOPS,
		Throughput:       req.Throughput,
	}
	body, err := opts.ToVolumeCreateMap()
	if err != nil {
		return "", err
	}

	var resp evsvolumes.JobResponse
	if err := s.doJSON(ctx, http.MethodPost, s.blockStore, s.blockStore.ServiceURL("cloudvolumes"), body, &resp); err != nil {
		return "", err
	}
	if resp.JobID == "" {
		return "", fmt.Errorf("EVS create volume response is missing a job ID")
	}

	// EVS exposes job status under v1 even when volume creation uses v3.
	jobURL, err := url.Parse(s.blockStore.ServiceURL("jobs", resp.JobID))
	if err != nil {
		return "", fmt.Errorf("build EVS job URL: %w", err)
	}
	jobURL.Path = strings.Replace(jobURL.Path, "/v3/", "/v1/", 1)

	jobCtx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	for jobCtx.Err() == nil {
		var job evsvolumes.JobStatus
		if err := s.doJSON(jobCtx, http.MethodGet, s.blockStore, jobURL.String(), nil, &job); err != nil {
			return "", err
		}
		switch job.Status {
		case "SUCCESS":
			if job.Entities.VolumeID == "" {
				return "", fmt.Errorf("EVS create volume job %s finished without a volume ID", resp.JobID)
			}
			return job.Entities.VolumeID, nil
		case "FAIL":
			return "", fmt.Errorf("EVS create volume job %s failed (%s): %s", resp.JobID, job.ErrorCode, job.FailReason)
		}
		select {
		case <-jobCtx.Done():
		case <-time.After(3 * time.Second):
		}
	}
	return "", fmt.Errorf("waiting for EVS create volume job %s: %w", resp.JobID, jobCtx.Err())
}

// checkEncryption verifies that a new volume uses the requested KMS key. A volume restored
// from a snapshot inherits the encryption of its source, so it may differ from the request.
// Such a volume is deleted, because encryption cannot be changed later.
func (s *Service) checkEncryption(ctx context.Context, volume *backend.Volume, kmsKeyID string) error {
	if kmsKeyID == "" || strings.EqualFold(volume.KMSKeyID, kmsKeyID) {
		return nil
	}
	s.loggerOrDefault().Warn("deleting EVS volume without the requested encryption", "volume_id", volume.ID, "cmk_id", volume.KMSKeyID, "kms_key_id", kmsKeyID)
	if err := s.DeleteVolume(ctx, volume.ID); err != nil {
		return fmt.Errorf("EVS volume %s has KMS key %q instead of %q, and deleting it failed: %w", volume.ID, volume.KMSKeyID, kmsKeyID, err)
	}
	return fmt.Errorf("EVS volume %s has KMS key %q instead of %q and was deleted", volume.ID, volume.KMSKeyID, kmsKeyID)
}

func (s *Service) DeleteVolume(ctx context.Context, volumeID string) error {
	logger := s.loggerOrDefault().With("volume_id", volumeID)
	logger.Info("deleting EVS volume")
	if err := s.doJSON(ctx, http.MethodDelete, s.blockStore, s.blockStore.ServiceURL("volumes", volumeID), nil, nil); err != nil {
		logger.Error("delete EVS volume request failed", "error", err)
		return err
	}
	logger.Info("delete EVS volume request accepted")
	return nil
}

func (s *Service) AttachVolume(ctx context.Context, volumeID, serverID string) (*backend.Attachment, error) {
	logger := s.loggerOrDefault().With("volume_id", volumeID, "server_id", serverID)
	logger.Info("attaching EVS volume")
	body := map[string]any{
		"volumeAttachment": map[string]any{
			"volumeId": volumeID,
		},
	}

	var resp struct {
		Attachment attachmentPayload `json:"volumeAttachment"`
	}
	if err := s.doJSON(ctx, http.MethodPost, s.compute, s.compute.ServiceURL("servers", serverID, "os-volume_attachments"), body, &resp); err != nil {
		logger.Error("attach EVS volume request failed", "error", err)
		return nil, err
	}
	logger.Info("EVS volume attach request accepted", "attachment_id", resp.Attachment.ID, "device", resp.Attachment.Device)

	return &backend.Attachment{
		ID:       resp.Attachment.ID,
		ServerID: serverID,
		VolumeID: volumeID,
		Device:   resp.Attachment.Device,
	}, nil
}

func (s *Service) DetachVolume(ctx context.Context, volumeID, serverID string) error {
	logger := s.loggerOrDefault().With("volume_id", volumeID, "server_id", serverID)
	logger.Info("detaching EVS volume")
	volume, err := s.GetVolume(ctx, volumeID)
	if err != nil {
		logger.Error("get EVS volume before detach failed", "error", err)
		return err
	}

	for _, attachment := range volume.Attachments {
		if attachment.ServerID != serverID {
			continue
		}

		logger = logger.With("attachment_id", attachment.ID, "device", attachment.Device)
		if err := s.doJSON(ctx, http.MethodDelete, s.compute, s.compute.ServiceURL("servers", serverID, "os-volume_attachments", attachment.ID), nil, nil); err != nil {
			logger.Error("detach EVS volume request failed", "error", err)
			return err
		}
		logger.Info("waiting for EVS volume attachment to be removed")
		if err := s.waitForVolumeDetached(ctx, volumeID, serverID); err != nil {
			logger.Error("EVS volume attachment was not removed", "error", err)
			return err
		}
		logger.Info("EVS volume detached")
		return nil
	}

	logger.Info("EVS volume was already detached from server")
	return nil
}

func (s *Service) ExpandVolume(ctx context.Context, volumeID string, newSizeBytes int64) (int64, error) {
	requestedSizeBytes := sizeBytesToGiB(newSizeBytes) * gibibyte
	logger := s.loggerOrDefault().With("volume_id", volumeID, "requested_bytes", newSizeBytes, "requested_gib", sizeBytesToGiB(newSizeBytes))
	logger.Info("expanding EVS volume")

	body := map[string]any{
		"os-extend": map[string]any{
			"new_size": sizeBytesToGiB(newSizeBytes),
		},
	}

	if err := s.doJSON(ctx, http.MethodPost, s.blockStore, s.blockStore.ServiceURL("volumes", volumeID, "action"), body, nil); err != nil {
		logger.Error("expand EVS volume request failed", "error", err)
		return 0, err
	}
	logger.Info("waiting for EVS volume expansion")

	volume, err := s.waitForExpandedVolume(ctx, volumeID, requestedSizeBytes)
	if err != nil {
		logger.Error("EVS volume expansion did not complete", "error", err)
		return 0, err
	}
	logger.Info("EVS volume expanded", "capacity_bytes", volume.SizeBytes, "status", volume.Status)

	return volume.SizeBytes, nil
}

func (s *Service) GetVolume(ctx context.Context, volumeID string) (*backend.Volume, error) {
	var resp struct {
		Volume volumePayload `json:"volume"`
	}
	if err := s.doJSON(ctx, http.MethodGet, s.blockStore, s.blockStore.ServiceURL("volumes", volumeID), nil, &resp); err != nil {
		return nil, err
	}

	return resp.Volume.toDomain(), nil
}

func (s *Service) CreateSnapshot(ctx context.Context, volumeID, name string) (*backend.Snapshot, error) {
	logger := s.loggerOrDefault().With("volume_id", volumeID, "snapshot_name", name)
	logger.Info("creating EVS snapshot")

	snapshot, err := blocksnapshots.Create(s.blockStore, blocksnapshots.CreateOpts{
		VolumeID: volumeID,
		Name:     name,
		Force:    true,
	})
	if err != nil {
		logger.Error("create EVS snapshot request failed", "error", err)
		return nil, err
	}

	logger = logger.With("snapshot_id", snapshot.ID)
	logger.Info("waiting for EVS snapshot to become available")

	readySnapshot, err := s.waitForSnapshotStatus(ctx, snapshot.ID, "available")
	if err != nil {
		logger.Error("EVS snapshot did not become available", "error", err)
		return nil, err
	}
	logger.Info("EVS snapshot created", "status", readySnapshot.Status)

	return readySnapshot, nil
}

func (s *Service) DeleteSnapshot(ctx context.Context, snapshotID string) error {
	logger := s.loggerOrDefault().With("snapshot_id", snapshotID)
	logger.Info("deleting EVS snapshot")

	if err := blocksnapshots.Delete(s.blockStore, snapshotID); err != nil {
		logger.Error("delete EVS snapshot request failed", "error", err)
		return err
	}
	logger.Info("delete EVS snapshot request accepted")
	return nil
}

func (s *Service) GetSnapshot(ctx context.Context, snapshotID string) (*backend.Snapshot, error) {
	_ = ctx

	snapshot, err := blocksnapshots.Get(s.blockStore, snapshotID)
	if err != nil {
		return nil, err
	}

	return toBackendSnapshot(snapshot), nil
}

func (s *Service) ListSnapshots(ctx context.Context, req backend.ListSnapshotsRequest) ([]*backend.Snapshot, error) {
	_ = ctx

	opts := blocksnapshots.ListOpts{
		Name:     strings.TrimSpace(req.Name),
		VolumeID: strings.TrimSpace(req.SourceVolumeID),
	}

	list, err := blocksnapshots.List(s.blockStore, opts)
	if err != nil {
		return nil, err
	}
	items := list.Snapshots

	snapshots := make([]*backend.Snapshot, 0, len(items))
	for i := range items {
		if req.ID != "" && items[i].ID != req.ID {
			continue
		}
		snapshots = append(snapshots, toBackendSnapshot(&items[i]))
	}

	return snapshots, nil
}

func (s *Service) loggerOrDefault() *slog.Logger {
	if s.logger != nil {
		return s.logger
	}
	return slog.Default().With("component", "evs-service")
}

func (s *Service) waitForVolumeStatus(ctx context.Context, volumeID, desired string) (*backend.Volume, error) {
	deadline := time.Now().Add(s.cfg.Timeout)

	for {
		volume, err := s.GetVolume(ctx, volumeID)
		if err != nil {
			return nil, err
		}
		if volume.Status == desired {
			return volume, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timed out waiting for volume %s to reach %s, last state %s", volumeID, desired, volume.Status)
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

func (s *Service) waitForExpandedVolume(ctx context.Context, volumeID string, requestedSizeBytes int64) (*backend.Volume, error) {
	deadline := time.Now().Add(s.cfg.Timeout)

	for {
		volume, err := s.GetVolume(ctx, volumeID)
		if err != nil {
			return nil, err
		}
		if volume.SizeBytes >= requestedSizeBytes && expansionReadyStatus(volume.Status) {
			return volume, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timed out waiting for volume %s to expand to %d bytes, last size %d, last state %s", volumeID, requestedSizeBytes, volume.SizeBytes, volume.Status)
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

func (s *Service) waitForSnapshotStatus(ctx context.Context, snapshotID, desired string) (*backend.Snapshot, error) {
	deadline := time.Now().Add(s.cfg.Timeout)

	for {
		snapshot, err := s.GetSnapshot(ctx, snapshotID)
		if err != nil {
			return nil, err
		}
		if snapshot.Status == desired {
			return snapshot, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timed out waiting for snapshot %s to reach %s, last state %s", snapshotID, desired, snapshot.Status)
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

func (s *Service) waitForVolumeDetached(ctx context.Context, volumeID, serverID string) error {
	return waitForAttachmentGone(ctx, s.cfg.Timeout, 3*time.Second, volumeID, serverID, s.GetVolume)
}

func waitForAttachmentGone(
	ctx context.Context,
	timeout time.Duration,
	pollInterval time.Duration,
	volumeID string,
	serverID string,
	getVolume func(context.Context, string) (*backend.Volume, error),
) error {
	if pollInterval <= 0 {
		pollInterval = time.Second
	}
	deadline := time.Now().Add(timeout)

	for {
		volume, err := getVolume(ctx, volumeID)
		if err != nil {
			return err
		}
		if !hasAttachmentForServer(volume.Attachments, serverID) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for volume %s to detach from server %s", volumeID, serverID)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

func hasAttachmentForServer(attachments []backend.Attachment, serverID string) bool {
	for _, attachment := range attachments {
		if attachment.ServerID == serverID {
			return true
		}
	}

	return false
}

func (s *Service) doJSON(ctx context.Context, method string, client *golangsdk.ServiceClient, url string, body any, out any) error {
	_ = ctx

	headers := map[string]string{
		"Accept": "application/json",
	}

	options := &golangsdk.RequestOpts{
		MoreHeaders:  headers,
		OkCodes:      okCodes(method),
		JSONBody:     body,
		JSONResponse: out,
	}

	_, err := client.Request(method, url, options)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, url, err)
	}

	return nil
}

func okCodes(method string) []int {
	switch method {
	case http.MethodPost:
		return []int{http.StatusAccepted, http.StatusCreated, http.StatusOK}
	case http.MethodDelete:
		return []int{http.StatusAccepted, http.StatusNoContent, http.StatusNotFound}
	default:
		return []int{http.StatusOK}
	}
}

func expansionReadyStatus(status string) bool {
	switch status {
	case "available", "in-use":
		return true
	default:
		return false
	}
}

type volumePayload struct {
	ID               string              `json:"id"`
	Name             string              `json:"name"`
	Status           string              `json:"status"`
	AvailabilityZone string              `json:"availability_zone"`
	VolumeType       string              `json:"volume_type"`
	SizeGiB          int64               `json:"size"`
	Attachments      []attachmentPayload `json:"attachments"`
	Metadata         map[string]string   `json:"metadata"`
}

func (p volumePayload) toDomain() *backend.Volume {
	attachments := make([]backend.Attachment, 0, len(p.Attachments))
	for _, attachment := range p.Attachments {
		attachments = append(attachments, backend.Attachment{
			ID:       attachment.ID,
			ServerID: attachment.ServerID,
			VolumeID: attachment.VolumeID,
			Device:   attachment.Device,
		})
	}

	return &backend.Volume{
		ID:               p.ID,
		Name:             p.Name,
		Status:           p.Status,
		AvailabilityZone: p.AvailabilityZone,
		VolumeType:       p.VolumeType,
		SizeBytes:        p.SizeGiB * gibibyte,
		Attachments:      attachments,
		KMSKeyID:         p.kmsKeyID(),
	}
}

// kmsKeyID returns the encryption key from the metadata; the encrypted field is not supported by EVS.
func (p volumePayload) kmsKeyID() string {
	if p.Metadata[backendevs.MetadataEncrypted] != "1" {
		return ""
	}
	return p.Metadata[backendevs.MetadataCMKID]
}

type attachmentPayload struct {
	ID       string `json:"id"`
	ServerID string `json:"server_id"`
	VolumeID string `json:"volume_id"`
	Device   string `json:"device"`
}

func toBackendSnapshot(snapshot *blocksnapshots.Snapshot) *backend.Snapshot {
	if snapshot == nil {
		return nil
	}

	return &backend.Snapshot{
		ID:             snapshot.ID,
		Name:           snapshot.Name,
		Description:    snapshot.Description,
		SourceVolumeID: snapshot.VolumeID,
		Status:         snapshot.Status,
		SizeBytes:      int64(snapshot.Size) * gibibyte,
		CreatedAt:      snapshot.CreatedAt,
		ReadyToUse:     snapshot.Status == "available",
	}
}
