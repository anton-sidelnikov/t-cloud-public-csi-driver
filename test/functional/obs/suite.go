//go:build functional

// Package obsfunctional checks the OBS bucket service against the cloud, and the driver on a
// cluster. The API tests do not need a cluster.
package obsfunctional

import (
	"os"
	"sync"
	"testing"

	"t-cloud-public-csi-driver/internal/cloud/accesskeys"
	"t-cloud-public-csi-driver/internal/cloud/obs"
	"t-cloud-public-csi-driver/internal/config"
	"t-cloud-public-csi-driver/test/functional/framework"
)

const (
	driverName       = "csi.obs.tcloudpublic.com"
	driverNamespace  = "tcloud-public-csi-obs"
	storageClassName = "tcloud-public-obs"
	// pfsStorageClassName is created by the lifecycle test for parallel file systems.
	pfsStorageClassName = "tcloud-public-obs-func-pfs"
)

var (
	driverBootstrapMu  sync.Mutex
	driverBootstrapped bool
)

// loadConfig returns the driver configuration of the OBS backend: OS_ACCESS_KEY and
// OS_SECRET_KEY when they are set, the password credentials otherwise.
func loadConfig(t *testing.T) config.Config {
	t.Helper()

	framework.RequireEnv(t, "OS_REGION")
	t.Setenv("CSI_BACKEND", config.BackendOBS)
	cfg, err := config.FromEnv()
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	return cfg
}

func newService(t *testing.T) *obs.Service {
	t.Helper()

	cfg := loadConfig(t)
	service, err := obs.NewService(cfg, accesskeys.AuthOptions(cfg))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return service
}

// obsDriver installs the driver with OS_ACCESS_KEY and OS_SECRET_KEY when they are set,
// so that it uses them, and with the password credentials only otherwise.
func obsDriver(t *testing.T) framework.Driver {
	t.Helper()

	return framework.Driver{
		Name:       driverName,
		DeployPath: framework.RepoPath(t, "deploy", "kubernetes", "cce", "obs"),
		Namespace:  driverNamespace,
		Controller: "tcloud-public-csi-controller-obs",
		Node:       "tcloud-public-csi-node-obs",
		ExtraSecret: map[string]string{
			"OS_ACCESS_KEY":     os.Getenv("OS_ACCESS_KEY"),
			"OS_SECRET_KEY":     os.Getenv("OS_SECRET_KEY"),
			"OS_SECURITY_TOKEN": os.Getenv("OS_SECURITY_TOKEN"),
		},
	}
}

func ensureDriverInstalled(t *testing.T, cfg framework.Config, k *framework.Kubectl) {
	t.Helper()

	driverBootstrapMu.Lock()
	defer driverBootstrapMu.Unlock()

	if driverBootstrapped {
		t.Log("step: reuse existing deployed OBS CSI driver")
		return
	}

	obsDriver(t).Install(t, cfg, k)
	driverBootstrapped = true
}
