package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	backendobs "t-cloud-public-csi-driver/internal/backend/obs"
	"t-cloud-public-csi-driver/internal/cloud/obs"
	"t-cloud-public-csi-driver/internal/config"
	"t-cloud-public-csi-driver/internal/driver"
	"t-cloud-public-csi-driver/internal/version"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == backendobs.CredentialsCommand {
		if err := obs.WriteCredentials(os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{}))
	slog.SetDefault(logger)
	build := version.Get()
	logger.Info("starting T Cloud Public CSI driver", "version", build.Version, "commit", build.Commit, "build_date", build.Date)

	cfg, err := config.FromEnv()
	if err != nil {
		logger.Error("load config", "error", err)
		os.Exit(1)
	}

	drv, err := driver.New(cfg)
	if err != nil {
		logger.Error("init driver", "error", err)
		os.Exit(1)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if err := drv.Run(ctx); err != nil {
		logger.Error("run driver", "error", err)
		os.Exit(1)
	}
}
