package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/takiren/network-camsim/internal/camera"
	"github.com/takiren/network-camsim/internal/config"
)

const defaultConfigFile = "camsim.yaml"

func newServeCmd() *cobra.Command {
	var (
		cfgPath string
		verbose bool
	)
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the camera simulator daemon",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			level := slog.LevelInfo
			if verbose {
				level = slog.LevelDebug
			}
			log := slog.New(slog.NewTextHandler(cmd.ErrOrStderr(), &slog.HandlerOptions{Level: level}))
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return runServe(ctx, cfgPath, log, nil)
		},
	}
	cmd.Flags().StringVarP(&cfgPath, "config", "c", defaultConfigFile, "configuration file")
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "enable debug logging")
	return cmd
}

// runServe loads the configuration, starts every camera and serves until ctx
// is done, then shuts down gracefully. ready, if not nil, is called once all
// cameras are running.
func runServe(ctx context.Context, cfgPath string, log *slog.Logger, ready func(*camera.Manager, *camera.PathStrategy)) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	if cfg.Network.Mode != config.ModePath {
		return fmt.Errorf("network.mode %q is not implemented yet (only %q is supported)", cfg.Network.Mode, config.ModePath)
	}
	cams, err := cfg.ResolveCameras()
	if err != nil {
		return err
	}
	sources, err := camera.LoadSources(cfg.Sources)
	if err != nil {
		return err
	}

	opts := camera.PathOptionsFromConfig(cfg)
	opts.Logger = log
	strategy, err := camera.NewPathStrategy(opts)
	if err != nil {
		return err
	}
	mgr := camera.NewManager(sources, strategy, camera.WithLogger(log))
	defer mgr.Close()

	var errs []error
	for _, c := range cams {
		if _, err := mgr.Add(c); err != nil {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	log.Info("camsim started", "version", version, "mode", cfg.Network.Mode,
		"rtsp", opts.Address, "udp", opts.UDPRTPAddress, "cameras", len(cams))
	if ready != nil {
		ready(mgr, strategy)
	}

	<-ctx.Done()
	log.Info("shutting down")
	return nil
}
