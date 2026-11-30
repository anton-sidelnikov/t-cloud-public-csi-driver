package backend

import (
	"errors"
	"fmt"
	"slices"

	"github.com/container-storage-interface/spec/lib/go/csi"
)

// Validate checks that the advertised CSI capabilities of a backend match the
// interfaces its driver and service implement.
func Validate(driver Driver, service Service) error {
	if driver == nil || service == nil {
		return errors.New("backend driver and service are required")
	}

	_, isBlock := driver.(BlockDriver)
	_, isShare := driver.(FileShareDriver)
	_, isFUSE := driver.(FUSEDriver)
	if count(isBlock, isShare, isFUSE) != 1 {
		return fmt.Errorf("backend %s must implement exactly one of BlockDriver, FileShareDriver or FUSEDriver", driver.Name())
	}
	// FUSE volumes are mounted like file shares: no attach and no node expansion.
	isShare = isShare || isFUSE

	controllerCaps := driver.ControllerCapabilities()
	nodeCaps := driver.NodeCapabilities()

	if !slices.Contains(nodeCaps, csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME) {
		return fmt.Errorf("backend %s must support node STAGE_UNSTAGE_VOLUME", driver.Name())
	}

	publish := slices.Contains(controllerCaps, csi.ControllerServiceCapability_RPC_PUBLISH_UNPUBLISH_VOLUME)
	if isBlock && !publish {
		return fmt.Errorf("block backend %s must support controller PUBLISH_UNPUBLISH_VOLUME", driver.Name())
	}
	if isShare && publish {
		return fmt.Errorf("file share backend %s must not support controller PUBLISH_UNPUBLISH_VOLUME", driver.Name())
	}
	if _, ok := service.(Attacher); publish && !ok {
		return fmt.Errorf("backend %s advertises PUBLISH_UNPUBLISH_VOLUME but its service does not implement Attacher", driver.Name())
	}

	if isShare && slices.Contains(nodeCaps, csi.NodeServiceCapability_RPC_EXPAND_VOLUME) {
		return fmt.Errorf("file share backend %s must not support node EXPAND_VOLUME", driver.Name())
	}

	if _, ok := service.(VolumeGetter); slices.Contains(controllerCaps, csi.ControllerServiceCapability_RPC_GET_VOLUME) && !ok {
		return fmt.Errorf("backend %s advertises GET_VOLUME but its service does not implement VolumeGetter", driver.Name())
	}
	if slices.Contains(controllerCaps, csi.ControllerServiceCapability_RPC_LIST_VOLUMES) {
		return fmt.Errorf("backend %s advertises LIST_VOLUMES, which the driver does not implement", driver.Name())
	}
	if slices.Contains(controllerCaps, csi.ControllerServiceCapability_RPC_VOLUME_CONDITION) &&
		!slices.Contains(controllerCaps, csi.ControllerServiceCapability_RPC_GET_VOLUME) {
		return fmt.Errorf("backend %s advertises VOLUME_CONDITION without GET_VOLUME", driver.Name())
	}

	snapshots := slices.Contains(controllerCaps, csi.ControllerServiceCapability_RPC_CREATE_DELETE_SNAPSHOT) ||
		slices.Contains(controllerCaps, csi.ControllerServiceCapability_RPC_LIST_SNAPSHOTS)
	if _, ok := service.(Snapshotter); snapshots && !ok {
		return fmt.Errorf("backend %s advertises snapshot capabilities but its service does not implement Snapshotter", driver.Name())
	}

	return nil
}

func count(values ...bool) int {
	n := 0
	for _, value := range values {
		if value {
			n++
		}
	}
	return n
}
