package main

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"os"
	"os/signal"
	"slices"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/takiren/network-camsim/internal/api"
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
// cameras are running; its PathStrategy is nil outside path mode.
func runServe(ctx context.Context, cfgPath string, log *slog.Logger, ready func(*camera.Manager, *camera.PathStrategy)) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	cams, err := cfg.ResolveCameras()
	if err != nil {
		return err
	}
	sources, err := camera.LoadSources(cfg.Sources)
	if err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(sources)) {
		if sources[name].ImageDir == nil && sources[name].Snapshot == nil {
			log.Warn("snapshot file not found; cameras on this source have no snapshot",
				"source", name, "snapshot", cfg.Sources[name].Snapshot)
		}
	}

	strategy, attrs, err := newStrategy(cfg, cams, log)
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
	apiSrv := api.New(api.Options{Config: cfg, Manager: mgr, Version: version, Logger: log})
	apiAddr, err := apiSrv.Start(cfg.API.Listen)
	if err != nil {
		return err
	}
	defer apiSrv.Close() // before mgr.Close: no API request touches a closed manager

	log.Info("camsim started", append([]any{"version", version, "mode", cfg.Network.Mode,
		"api", apiAddr.String(), "cameras", len(cams)}, attrs...)...)
	if ready != nil {
		ps, _ := strategy.(*camera.PathStrategy) // nil outside path mode
		ready(mgr, ps)
	}

	<-ctx.Done()
	log.Info("shutting down")
	return nil
}
