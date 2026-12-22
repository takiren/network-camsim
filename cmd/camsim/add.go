package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"text/tabwriter"

	"github.com/goccy/go-yaml"
	"github.com/spf13/cobra"

	"github.com/takiren/network-camsim/internal/config"
)

// defaultAddName is the prefix used by add when NAME is omitted.
const defaultAddName = "cam"

func newAddCmd() *cobra.Command {
	var (
		apiFlag                  string
		file                     string
		count, onvifPort         int
		source, ip               string
		user, password           string
		noAuth                   bool
		manufacturer, model      string
		specFlags                = []string{"count", "source", "ip", "onvif-port", "user", "password", "no-auth", "manufacturer", "model"}
		errFileWithNameOrOptions = errors.New("-f cannot be combined with NAME or camera options")
	)
	cmd := &cobra.Command{
		Use:   "add [NAME] [--count N] [options] | -f FILE",
		Short: "Add cameras",
		Long: `Add cameras to the running daemon.

With --count N, cameras NAME-01..NAME-N are added; when cameras of that
form already exist, numbering continues after the highest one (gate-11..20
after gate-01..10). Without NAME, the prefix "cam" is used and one camera
is added unless --count says otherwise.

The name, the RTSP URL and the ONVIF device service URL of every added camera
are printed.

With -f, the cameras are read from a YAML file written like the cameras:
section of the configuration file: either a list of camera elements or a
document with a single cameras: key. Use -f - to read standard input.`,
		Args: usageArgs(cobra.MaximumNArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			flags := cmd.Flags()
			var specs []config.CameraSpec
			if flags.Changed("file") {
				if len(args) > 0 {
					return usageError{errFileWithNameOrOptions}
				}
				for _, f := range specFlags {
					if flags.Changed(f) {
						return usageError{errFileWithNameOrOptions}
					}
				}
				var err error
				specs, err = readCamerasFile(cmd.InOrStdin(), file)
				if err != nil {
					return usageError{err}
				}
			} else {
				spec := config.CameraSpec{Name: defaultAddName}
				if len(args) == 1 {
					spec.Name = args[0]
				}
				if err := config.ValidateName(spec.Name); err != nil {
					return usageError{err}
				}
				switch {
				case flags.Changed("count"):
					if count < 1 || count > config.MaxCount {
						return usagef("--count must be between 1 and %d", config.MaxCount)
					}
					// As in the configuration file, a fixed IP is fine for
					// a single camera (e.g. gate-11 after gate-01..10).
					if ip != "" && count > 1 {
						return usagef("--ip cannot be combined with --count greater than 1")
					}
					spec.Count = &count
				case len(args) == 0:
					one := 1
					spec.Count = &one
				}
				spec.IP = ip
				if flags.Changed("onvif-port") {
					if onvifPort < 1 || onvifPort > 65535 {
						return usagef("--onvif-port must be between 1 and 65535")
					}
					spec.ONVIFPort = &onvifPort
				}
				if noAuth && (flags.Changed("user") || flags.Changed("password")) {
					return usagef("--no-auth cannot be combined with --user or --password")
				}
				if flags.Changed("source") {
					spec.Source = &source
				}
				switch {
				case noAuth:
					spec.Auth = &config.AuthSpec{Disabled: true}
				case flags.Changed("user") || flags.Changed("password"):
					spec.Auth = &config.AuthSpec{}
					if flags.Changed("user") {
						spec.Auth.User = &user
					}
					if flags.Changed("password") {
						spec.Auth.Password = &password
					}
				}
				if flags.Changed("manufacturer") || flags.Changed("model") {
					spec.Device = &config.DeviceSpec{}
					if flags.Changed("manufacturer") {
						spec.Device.Manufacturer = &manufacturer
					}
					if flags.Changed("model") {
						spec.Device.Model = &model
					}
				}
				specs = []config.CameraSpec{spec}
			}

			c, err := newClient(apiFlag)
			if err != nil {
				return err
			}
			added, err := c.AddCameras(cmd.Context(), specs)
			if err != nil {
				return err
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			for _, a := range added {
				fmt.Fprintf(tw, "%s\t%s\t%s\n", a.Name, a.RTSPURL, orDash(a.ONVIFURL))
			}
			return tw.Flush()
		},
	}
	addAPIFlag(cmd, &apiFlag)
	f := cmd.Flags()
	f.StringVarP(&file, "file", "f", "", "add the cameras listed in a YAML file (- for standard input)")
	f.IntVar(&count, "count", 0, "add N cameras NAME-01..NAME-N, continuing the existing numbering")
	f.StringVar(&source, "source", "", "media source (default: defaults.source)")
	f.StringVar(&ip, "ip", "", "fixed IP address (ip mode; not with --count > 1)")
	f.IntVar(&onvifPort, "onvif-port", 0, "fixed ONVIF port (port mode; with --count N, the first of N consecutive ports)")
	f.StringVar(&user, "user", "", "user for authentication (default: defaults.auth)")
	f.StringVar(&password, "password", "", "password for authentication (default: defaults.auth)")
	f.BoolVar(&noAuth, "no-auth", false, "disable authentication")
	f.StringVar(&manufacturer, "manufacturer", "", "device manufacturer")
	f.StringVar(&model, "model", "", "device model")
	return cmd
}

// readCamerasFile reads camera elements from path ("-" for stdin): a YAML
// list of camera elements, or a document whose only key is cameras.
func readCamerasFile(stdin io.Reader, path string) ([]config.CameraSpec, error) {
	var (
		data []byte
		err  error
	)
	if path == "-" {
		data, err = io.ReadAll(stdin)
	} else {
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, fmt.Errorf("read cameras: %w", err)
	}
	specs, err := parseCameras(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return specs, nil
}

func parseCameras(data []byte) ([]config.CameraSpec, error) {
	var top any
	if err := yaml.Unmarshal(data, &top); err != nil {
		return nil, fmt.Errorf("parse cameras: %w", err)
	}
	var specs []config.CameraSpec
	switch top.(type) {
	case []any:
		if err := yaml.UnmarshalWithOptions(data, &specs, yaml.DisallowUnknownField()); err != nil {
			return nil, fmt.Errorf("parse cameras: %w", err)
		}
	case map[string]any:
		var doc struct {
			Cameras []config.CameraSpec `yaml:"cameras"`
		}
		if err := yaml.UnmarshalWithOptions(data, &doc, yaml.DisallowUnknownField()); err != nil {
			return nil, fmt.Errorf("parse cameras (only the cameras: key is allowed): %w", err)
		}
		specs = doc.Cameras
	case nil:
	default:
		return nil, errors.New("parse cameras: want a list of cameras or a cameras: key")
	}
	if len(specs) == 0 {
		return nil, errors.New("no cameras found")
	}
	return specs, nil
}
