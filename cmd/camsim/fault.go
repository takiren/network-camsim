package main

import (
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/takiren/network-camsim/internal/api"
	"github.com/takiren/network-camsim/internal/client"
	"github.com/takiren/network-camsim/internal/fault"
)

func newFaultCmd() *cobra.Command {
	var (
		apiFlag   string
		offline   string
		freeze    bool
		disc      bool
		loss      float64
		delay     time.Duration
		jitter    time.Duration
		idrOnly   bool
		rtspError string
		authFail  bool
		clockSkew time.Duration
		forDur    time.Duration
		clearAll  bool
		in        fault.Injection
	)
	cmd := &cobra.Command{
		Use:   "fault NAME|GLOB... FAULT... [--for DURATION] | --clear",
		Short: "Inject faults into cameras, or clear them",
		Long: `Inject faults into cameras selected by name or by shell glob (quote it:
'gate-*'). The names of the affected cameras are printed. A name that does not
exist or a glob that matches nothing is an error, but the other arguments are
still processed.

Faults last until cleared, or for the duration given with --for. Several can
be combined; a fault replaces an earlier one of the same kind and leaves the
others in effect. --disconnect is a single event.

--clear removes the faults injected with this command. Faults scheduled in the
configuration file (faults:) are not affected; if any remain in effect, they
are reported on standard error.`,
		Example: `  camsim fault entrance --offline --for 30s
  camsim fault entrance --offline=blackhole
  camsim fault 'gate-*' --loss 0.05 --delay 200ms --jitter 50ms
  camsim fault entrance --rtsp-error DESCRIBE=503
  camsim fault 'gate-*' --clear`,
		Args: usageArgs(func(_ *cobra.Command, args []string) error {
			if len(args) == 0 {
				return errors.New("specify camera names or globs")
			}
			for _, a := range args {
				if _, err := path.Match(a, ""); err != nil {
					return fmt.Errorf("invalid glob %q: %w", a, err)
				}
			}
			return nil
		}),
		PreRunE: func(cmd *cobra.Command, _ []string) error {
			changed := cmd.Flags().Changed
			if changed("offline") {
				in.Offline = &fault.Offline{Mode: fault.OfflineMode(offline)}
			}
			if freeze {
				in.Freeze = &fault.Freeze{}
			}
			if disc {
				in.Disconnect = &fault.Disconnect{}
			}
			if changed("loss") {
				in.Loss = &fault.Loss{Rate: loss}
			}
			if changed("delay") || changed("jitter") {
				in.Delay = &fault.Delay{Base: fault.Duration(delay), Jitter: fault.Duration(jitter)}
			}
			if idrOnly {
				in.IDROnly = &fault.IDROnly{}
			}
			if changed("rtsp-error") {
				e, err := fault.ParseRTSPError(rtspError)
				if err != nil {
					return usageError{err}
				}
				in.RTSPError = e
			}
			if authFail {
				in.AuthFail = &fault.AuthFail{}
			}
			if changed("clock-skew") {
				in.ClockSkew = &fault.ClockSkew{Offset: fault.Duration(clockSkew)}
			}
			if changed("for") && forDur <= 0 {
				return usagef("--for must be positive")
			}
			in.For = fault.Duration(forDur)
			if clearAll {
				if !in.IsEmpty() || changed("for") {
					return usagef("--clear cannot be combined with faults or --for")
				}
				return nil
			}
			if err := in.Validate(); err != nil {
				return usageError{err}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(apiFlag)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			cams, err := c.Cameras(ctx)
			if err != nil {
				return err
			}
			names, errs := selectCameras(cams, args)
			for _, n := range names {
				var cam *api.Camera
				if clearAll {
					cam, err = c.ClearFault(ctx, n)
				} else {
					cam, err = c.InjectFault(ctx, n, in)
				}
				if err != nil {
					if errors.Is(err, client.ErrUnreachable) {
						return err
					}
					errs = append(errs, err)
					continue
				}
				fmt.Fprintln(cmd.OutOrStdout(), n)
				if clearAll && len(cam.Faults) > 0 {
					fmt.Fprintf(cmd.ErrOrStderr(), "%s: still in effect from its scenario: %s\n", n, formatFaults(cam.Faults))
				}
			}
			return errors.Join(errs...)
		},
	}
	addAPIFlag(cmd, &apiFlag)
	f := cmd.Flags()
	f.StringVar(&offline, "offline", "", "stop answering: refuse (default) or blackhole; write --offline=blackhole")
	f.Lookup("offline").NoOptDefVal = string(fault.OfflineRefuse)
	f.BoolVar(&freeze, "freeze", false, "stop sending RTP but keep the sessions")
	f.BoolVar(&disc, "disconnect", false, "drop the current sessions once")
	f.Float64Var(&loss, "loss", 0, "drop this fraction of RTP packets (0 to 1)")
	f.DurationVar(&delay, "delay", 0, "delay RTP by this long (with --jitter, 30s at most)")
	f.DurationVar(&jitter, "jitter", 0, "vary the delay by up to this much either way")
	f.BoolVar(&idrOnly, "idr-only", false, "send IDR frames only")
	f.StringVar(&rtspError, "rtsp-error", "", "answer an RTSP method with a status code: METHOD=CODE, or CODE for every method (300 to 599)")
	f.BoolVar(&authFail, "auth-fail", false, "reject valid credentials")
	f.DurationVar(&clockSkew, "clock-skew", 0, "shift the ONVIF clock (e.g. 10m, -1h)")
	f.DurationVar(&forDur, "for", 0, "end the faults after this long (default: until cleared)")
	f.BoolVar(&clearAll, "clear", false, "clear the injected faults")
	return cmd
}

// selectCameras returns the names of cams matching any of args (names or
// globs), each once and in the order of cams, and an error for every
// argument that matches nothing.
func selectCameras(cams []api.Camera, args []string) ([]string, []error) {
	var (
		names []string
		errs  []error
	)
	matched := make([]bool, len(cams))
	for _, a := range args {
		found := false
		for i, c := range cams {
			if ok, _ := path.Match(a, c.Name); ok {
				matched[i], found = true, true
			}
		}
		switch {
		case found:
		case isGlob(a):
			errs = append(errs, fmt.Errorf("no cameras match %q", a))
		default:
			errs = append(errs, fmt.Errorf("camera %q not found", a))
		}
	}
	for i, c := range cams {
		if matched[i] {
			names = append(names, c.Name)
		}
	}
	return names, errs
}

// formatFaults describes the faults in effect, e.g.
// "loss 5% (25s left), freeze".
func formatFaults(active []fault.Active) string {
	parts := make([]string, 0, len(active))
	for _, a := range active {
		s := formatSet(a.Fault)
		if !a.Until.IsZero() {
			s += " (" + shortDuration(a.Remaining.D()) + " left)"
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, ", ")
}

// formatSet describes the faults of s with their parameters.
func formatSet(s fault.Set) string {
	parts := make([]string, 0, 1)
	for _, k := range s.Kinds() {
		p := string(k)
		switch k {
		case fault.KindOffline:
			p += " " + string(s.Offline.EffectiveMode())
		case fault.KindLoss:
			p += " " + strconv.FormatFloat(s.Loss.Rate*100, 'g', 4, 64) + "%"
			if s.Loss.Burst > 1 {
				p += " burst " + strconv.Itoa(s.Loss.Burst)
			}
		case fault.KindDelay:
			p += " " + shortDuration(s.Delay.Base.D())
			if s.Delay.Jitter > 0 {
				p += "±" + shortDuration(s.Delay.Jitter.D())
			}
		case fault.KindTSJump:
			if s.TSJump.Offset != 0 {
				p += " " + shortDuration(s.TSJump.Offset.D())
			}
		case fault.KindRTSPError:
			p += " "
			if s.RTSPError.Method != "" {
				p += s.RTSPError.Method + "="
			}
			p += strconv.Itoa(s.RTSPError.Status)
		case fault.KindONVIFError:
			p += formatActions(s.ONVIFError.Actions)
		case fault.KindONVIFDelay:
			p += " " + shortDuration(s.ONVIFDelay.Delay.D()) + formatActions(s.ONVIFDelay.Actions)
		case fault.KindClockSkew:
			p += " " + shortDuration(s.ClockSkew.Offset.D())
		case fault.KindDisconnect, fault.KindFreeze, fault.KindIDROnly, fault.KindAuthFail:
		}
		parts = append(parts, p)
	}
	return strings.Join(parts, " + ")
}

func formatActions(actions []string) string {
	if len(actions) == 0 {
		return ""
	}
	return " [" + strings.Join(actions, " ") + "]"
}

// shortDuration formats d without zero units at the end: "1m", "1h30m",
// "200ms". Durations of a second and more are rounded up to whole seconds,
// so that a remaining time never reads "0s" early.
func shortDuration(d time.Duration) string {
	if d >= time.Second {
		d = (d + time.Second - 1).Truncate(time.Second)
	} else if d > 0 {
		d = max(d.Round(time.Millisecond), time.Millisecond)
	}
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}
