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

	sdkobs "github.com/opentelekomcloud/gophertelekomcloud/openstack/obs"

	"t-cloud-public-csi-driver/internal/cloud/accesskeys"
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
	if err := os.Setenv("CSI_BACKEND", config.BackendOBS); err != nil {
		return err
	}
	cfg, err := config.FromEnv()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	authOpts := accesskeys.AuthOptions(cfg)
	clients, err := obs.NewClients(cfg, authOpts)
	if err != nil {
		return err
	}
	service, err := obs.NewService(cfg, authOpts)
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
