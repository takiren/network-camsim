package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/takiren/network-camsim/internal/api"
	"github.com/takiren/network-camsim/internal/client"
)

// addAPIFlag adds --api to a client command.
func addAPIFlag(cmd *cobra.Command, p *string) {
	cmd.Flags().StringVar(p, "api", "",
		"Control API address (default $"+client.EnvAPI+" or "+client.DefaultAPI+")")
}

// newClient returns a client for the API chosen by --api, $CAMSIM_API or the
// default.
func newClient(apiFlag string) (*client.Client, error) {
	c, err := client.New(client.ResolveAPI(apiFlag), nil)
	if err != nil {
		return nil, usageError{err}
	}
	return c, nil
}

const (
	outputTable = "table"
	outputJSON  = "json"
)

func newStatusCmd() *cobra.Command {
	var apiFlag, output string
	cmd := &cobra.Command{
		Use:   "status [NAME]",
		Short: "Show the daemon status and the cameras, or the details of one camera",
		Args:  usageArgs(cobra.MaximumNArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			if output != outputTable && output != outputJSON {
				return usagef("invalid output format %q (want %s or %s)", output, outputTable, outputJSON)
			}
			c, err := newClient(apiFlag)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(args) == 1 {
				d, err := c.Camera(cmd.Context(), args[0])
				if err != nil {
					return err
				}
				if output == outputJSON {
					return printJSON(out, d)
				}
				return printCameraDetail(out, d)
			}
			st, err := c.Status(cmd.Context())
			if err != nil {
				return err
			}
			if output == outputJSON {
				return printJSON(out, st)
			}
			return printStatus(out, st)
		},
	}
	addAPIFlag(cmd, &apiFlag)
	cmd.Flags().StringVarP(&output, "output", "o", outputTable, "output format: table or json")
	return cmd
}

func printJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func printStatus(w io.Writer, st *api.Status) error {
	uptime := time.Duration(st.UptimeSeconds * float64(time.Second))
	fmt.Fprintf(w, "camsim %s  mode=%s  uptime=%s  api=%s\n", st.Version, st.Mode, formatUptime(uptime), st.API)
	fmt.Fprintf(w, "cameras: %d (running %d, faulted %d)  sessions: %d\n\n",
		st.Summary.Cameras, st.Summary.Running, st.Summary.Faulted, st.Summary.Sessions)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tADDRESS\tRTSP\tONVIF\tONVIF PORT\tSTATE\tCLIENTS\tFAULT")
	for _, c := range st.Cameras {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\n", c.Name, c.Address, c.RTSPURL, orDash(c.ONVIFURL), formatPort(c.ONVIFPort), c.State, c.Clients, orDash(formatFaults(c.Faults)))
	}
	return tw.Flush()
}

func printCameraDetail(w io.Writer, d *api.CameraDetail) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	row := func(k, v string) {
		if k != "" {
			k += ":"
		}
		fmt.Fprintf(tw, "%s\t%s\n", k, v)
	}
	row("name", d.Name)
	row("state", d.State)
	row("source", d.Source)
	row("address", d.Address)
	if d.IP != "" {
		row("ip", d.IP)
	}
	row("rtsp", d.RTSPURL)
	row("onvif", orDash(d.ONVIFURL))
	row("onvif port", formatPort(d.ONVIFPort))
	row("snapshot", orDash(d.SnapshotURL))
	row("clients", strconv.Itoa(d.Clients))
	if d.Auth.Enabled {
		row("auth", d.Auth.User+" / "+d.Auth.Password)
	} else {
		row("auth", "none")
	}
	row("manufacturer", d.Device.Manufacturer)
	row("model", d.Device.Model)
	row("firmware", d.Device.Firmware)
	row("serial", d.Device.Serial)
	row("hardware id", d.Device.HardwareID)
	row("fault", orDash(formatFaults(d.Faults)))
	if sc := d.Scenario; sc != nil {
		loop := ""
		if sc.Schedule.Loop {
			loop = ", loop"
		}
		row("scenario", "started "+sc.StartedAt.Format(time.RFC3339)+loop)
		for _, st := range sc.Schedule.Steps {
			s := "after " + shortDuration(st.After.D()) + ": " + formatSet(st.Set)
			if st.For > 0 {
				s += " for " + shortDuration(st.For.D())
			}
			row("", s)
		}
	}
	return tw.Flush()
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// formatPort formats a port, "-" if there is none (0).
func formatPort(p int) string {
	if p == 0 {
		return "-"
	}
	return strconv.Itoa(p)
}

// formatUptime formats d like "2h13m", "4m05s" or "12s".
func formatUptime(d time.Duration) string {
	d = d.Truncate(time.Second)
	h := int(d / time.Hour)
	m := int(d % time.Hour / time.Minute)
	s := int(d % time.Minute / time.Second)
	switch {
	case h > 0:
		return fmt.Sprintf("%dh%02dm", h, m)
	case m > 0:
		return fmt.Sprintf("%dm%02ds", m, s)
	default:
		return fmt.Sprintf("%ds", s)
	}
}
