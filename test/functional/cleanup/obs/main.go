//go:build functional

// Command obs-cleanup deletes OBS buckets that the functional API tests left behind,
// together with their data. Buckets are account-wide, so only buckets with the test
// prefix that are older than -min-age are deleted.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	golangsdk "github.com/opentelekomcloud/gophertelekomcloud"
	"github.com/opentelekomcloud/gophertelekomcloud/openstack"
	"github.com/opentelekomcloud/gophertelekomcloud/openstack/identity/v3/credentials"
	sdkobs "github.com/opentelekomcloud/gophertelekomcloud/openstack/obs"

	"t-cloud-public-csi-driver/internal/cloud/obs"
	"t-cloud-public-csi-driver/internal/config"
)

const prefix = "tcpcsi-func-"

func main() {
	minAge := flag.Duration("min-age", time.Hour, "delete only test buckets older than this")
	timeout := flag.Duration("timeout", 10*time.Minute, "how long the cleanup may take")
	flag.Parse()

	if err := run(*minAge, *timeout); err != nil {
		log.Fatal(err)
	}
}

func run(minAge, timeout time.Duration) error {
	if err := setAccessKeys(); err != nil {
		return err
	}
	if err := os.Setenv("CSI_BACKEND", config.BackendOBS); err != nil {
		return err
	}
	cfg, err := config.FromEnv()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	clients, err := obs.NewClients(cfg)
	if err != nil {
		return err
	}
	service, err := obs.NewService(cfg)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	client, err := clients.Client(ctx)
	if err != nil {
		return err
	}

	list, err := client.ListBuckets(&sdkobs.ListBucketsInput{QueryLocation: true})
	if err != nil {
		return fmt.Errorf("list OBS buckets: %w", err)
	}
	var left []string
	for _, bucket := range list.Buckets {
		if !strings.HasPrefix(bucket.Name, prefix) || bucket.Location != cfg.Region || time.Since(bucket.CreationDate) < minAge {
			continue
		}
		log.Printf("deleting leaked OBS bucket %s", bucket.Name)
		if err := service.DeleteVolumeWithData(ctx, bucket.Name); err != nil {
			log.Printf("delete OBS bucket %s: %v", bucket.Name, err)
			left = append(left, bucket.Name)
		}
	}
	if len(left) > 0 {
		return fmt.Errorf("OBS test buckets left: %s", strings.Join(left, ", "))
	}
	log.Print("no OBS test buckets left")
	return nil
}

// setAccessKeys issues temporary access keys for the password credentials unless
// OS_ACCESS_KEY and OS_SECRET_KEY are set.
func setAccessKeys() error {
	if os.Getenv("OS_ACCESS_KEY") != "" && os.Getenv("OS_SECRET_KEY") != "" {
		return nil
	}
	provider, err := openstack.AuthenticatedClient(golangsdk.AuthOptions{
		IdentityEndpoint: os.Getenv("OS_AUTH_URL"),
		Username:         os.Getenv("OS_USERNAME"),
		Password:         os.Getenv("OS_PASSWORD"),
		DomainName:       os.Getenv("OS_DOMAIN_NAME"),
		TenantID:         os.Getenv("OS_PROJECT_ID"),
		TenantName:       os.Getenv("OS_PROJECT_NAME"),
	})
	if err != nil {
		return fmt.Errorf("authenticate: %w", err)
	}
	identity, err := openstack.NewIdentityV3(provider, golangsdk.EndpointOpts{})
	if err != nil {
		return fmt.Errorf("init IAM client: %w", err)
	}
	credential, err := credentials.CreateTemporary(identity, credentials.CreateTemporaryOpts{
		Methods: []string{"token"}, Token: provider.Token(), Duration: 900,
	}).Extract()
	if err != nil {
		return fmt.Errorf("issue temporary access keys: %w", err)
	}
	for key, value := range map[string]string{
		"OS_ACCESS_KEY": credential.AccessKey, "OS_SECRET_KEY": credential.SecretKey, "OS_SECURITY_TOKEN": credential.SecurityToken,
	} {
		if err := os.Setenv(key, value); err != nil {
			return err
		}
	}
	return nil
}
