package main

import (
	"fmt"
	"log/slog"
	"net/netip"

	"github.com/takiren/network-camsim/internal/camera"
	"github.com/takiren/network-camsim/internal/config"
	"github.com/takiren/network-camsim/internal/netif"
)

// newStrategy builds the endpoint strategy of network.mode. It also returns
// attributes describing it for the startup log.
func newStrategy(cfg *config.Config, cams []config.ResolvedCamera, log *slog.Logger) (camera.Strategy, []any, error) {
	switch cfg.Network.Mode {
	case config.ModePath:
		opts := camera.PathOptionsFromConfig(cfg)
		opts.Logger = log
		s, err := camera.NewPathStrategy(opts)
		if err != nil {
			return nil, nil, err
		}
		return s, []any{"rtsp", opts.Address, "udp", opts.UDPRTPAddress, "onvif", opts.HTTPAddress}, nil
	case config.ModeIP:
		return newIPStrategy(cfg, cams, log)
	case config.ModePort:
		opts := camera.PortOptionsFromConfig(cfg)
		opts.Logger = log
		s, err := camera.NewPortStrategy(opts)
		if err != nil {
			return nil, nil, err
		}
		return s, []any{"rtsp", opts.Address, "udp", opts.UDPRTPAddress,
			"onvif_host", opts.HTTPHost, "onvif_ports", cfg.Network.Port.ONVIFPorts}, nil
	default:
		return nil, nil, fmt.Errorf("unknown network.mode %q", cfg.Network.Mode) // rejected by config.Load
	}
}

// newIPStrategy sets up ip mode (design 4.2): it removes aliases left in
// the pool by a previous run, then returns a strategy that adds one alias
// per camera on network.ip.interface. Outside Linux it fails (the alias
// manager is a stub).
func newIPStrategy(cfg *config.Config, cams []config.ResolvedCamera, log *slog.Logger) (camera.Strategy, []any, error) {
	n := cfg.Network.IP
	prefix, err := netip.ParsePrefix(n.Pool) // validated by config.Load
	if err != nil {
		return nil, nil, fmt.Errorf("network.ip.pool: %w", err)
	}
	aliases, err := netif.NewAliasManager(n.Interface, prefix)
	if err != nil {
		return nil, nil, fmt.Errorf("ip mode: %w", err)
	}
	removed, err := aliases.Cleanup()
	if len(removed) > 0 {
		log.Info("removed stale camera ip aliases", "interface", n.Interface, "aliases", removed)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("ip mode: clean up stale aliases: %w", err)
	}
	pool, err := netif.NewPool(prefix)
	if err != nil {
		return nil, nil, err
	}
	opts := camera.IPOptionsFromConfig(cfg, cams)
	opts.Pool = pool
	opts.Aliases = aliases
	opts.Logger = log
	s, err := camera.NewIPStrategy(opts)
	if err != nil {
		return nil, nil, err
	}
	return s, []any{"interface", n.Interface, "pool", prefix,
		"rtsp_port", opts.RTSPPort, "udp_rtp_port", opts.UDPRTPPort, "onvif_port", opts.HTTP.Port}, nil
}
