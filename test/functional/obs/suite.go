//go:build functional

// Package obsfunctional checks the OBS bucket service against the cloud, and the driver on a
// cluster. The API tests do not need a cluster.
package obsfunctional

import (
	"os"
	"sync"
	"testing"

	golangsdk "github.com/opentelekomcloud/gophertelekomcloud"
	"github.com/opentelekomcloud/gophertelekomcloud/openstack"
	"github.com/opentelekomcloud/gophertelekomcloud/openstack/identity/v3/credentials"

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

	// temporaryKeyDuration covers a full functional run; the driver does not renew the keys.
	temporaryKeyDuration = 3 * 60 * 60
)

type accessKeys struct {
	AccessKey, SecretKey, SecurityToken string
}

var (
	keysOnce sync.Once
	keys     accessKeys
	keysErr  error

	driverBootstrapMu  sync.Mutex
	driverBootstrapped bool
)

// testAccessKeys returns OS_ACCESS_KEY and OS_SECRET_KEY, or temporary keys issued once for
// the password credentials.
func testAccessKeys(t *testing.T) accessKeys {
	t.Helper()

	if ak, sk := os.Getenv("OS_ACCESS_KEY"), os.Getenv("OS_SECRET_KEY"); ak != "" && sk != "" {
		return accessKeys{AccessKey: ak, SecretKey: sk, SecurityToken: os.Getenv("OS_SECURITY_TOKEN")}
	}
	for _, key := range []string{"OS_AUTH_URL", "OS_REGION", "OS_USERNAME", "OS_PASSWORD"} {
		framework.RequireEnv(t, key)
	}
	keysOnce.Do(func() {
		var provider *golangsdk.ProviderClient
		provider, keysErr = openstack.AuthenticatedClient(golangsdk.AuthOptions{
			IdentityEndpoint: os.Getenv("OS_AUTH_URL"),
			Username:         os.Getenv("OS_USERNAME"),
			Password:         os.Getenv("OS_PASSWORD"),
			DomainName:       os.Getenv("OS_DOMAIN_NAME"),
			TenantID:         os.Getenv("OS_PROJECT_ID"),
			TenantName:       os.Getenv("OS_PROJECT_NAME"),
		})
		if keysErr != nil {
			return
		}
		var identity *golangsdk.ServiceClient
		identity, keysErr = openstack.NewIdentityV3(provider, golangsdk.EndpointOpts{})
		if keysErr != nil {
			return
		}
		var credential *credentials.TemporaryCredential
		credential, keysErr = credentials.CreateTemporary(identity, credentials.CreateTemporaryOpts{
			Methods: []string{"token"}, Token: provider.Token(), Duration: temporaryKeyDuration,
		}).Extract()
		if keysErr == nil {
			keys = accessKeys{AccessKey: credential.AccessKey, SecretKey: credential.SecretKey, SecurityToken: credential.SecurityToken}
		}
	})
	if keysErr != nil {
		t.Fatalf("issue temporary access keys: %v", keysErr)
	}
	return keys
}

// loadConfig returns the driver configuration of the OBS backend with access keys only.
func loadConfig(t *testing.T) config.Config {
	t.Helper()

	k := testAccessKeys(t)
	framework.RequireEnv(t, "OS_REGION")
	for key, value := range map[string]string{
		"CSI_BACKEND": config.BackendOBS, "OS_ACCESS_KEY": k.AccessKey, "OS_SECRET_KEY": k.SecretKey, "OS_SECURITY_TOKEN": k.SecurityToken,
	} {
		t.Setenv(key, value)
	}
	cfg, err := config.FromEnv()
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	return cfg
}

func newService(t *testing.T) *obs.Service {
	t.Helper()

	service, err := obs.NewService(loadConfig(t))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return service
}

func obsDriver(t *testing.T) framework.Driver {
	t.Helper()

	k := testAccessKeys(t)
	return framework.Driver{
		Name:       driverName,
		DeployPath: framework.RepoPath(t, "deploy", "kubernetes", "cce", "obs"),
		Namespace:  driverNamespace,
		Controller: "tcloud-public-csi-controller-obs",
		Node:       "tcloud-public-csi-node-obs",
		ExtraSecret: map[string]string{
			"OS_ACCESS_KEY":     k.AccessKey,
			"OS_SECRET_KEY":     k.SecretKey,
			"OS_SECURITY_TOKEN": k.SecurityToken,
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
