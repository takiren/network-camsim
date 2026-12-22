package main

import (
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/spf13/cobra"

	"github.com/takiren/network-camsim/internal/client"
)

func newRemoveCmd() *cobra.Command {
	var (
		apiFlag string
		all     bool
	)
	cmd := &cobra.Command{
		Use:   "remove NAME|GLOB... | --all",
		Short: "Remove cameras",
		Long: `Remove cameras by name or by shell glob (quote it: 'gate-*').
The names of the removed cameras are printed. A name that does not exist or a
glob that matches nothing is an error, but the other arguments are still
processed.`,
		Args: usageArgs(func(_ *cobra.Command, args []string) error {
			switch {
			case all && len(args) > 0:
				return errors.New("--all cannot be combined with names")
			case !all && len(args) == 0:
				return errors.New("specify camera names or globs, or --all")
			}
			for _, a := range args {
				if _, err := path.Match(a, ""); err != nil {
					return fmt.Errorf("invalid glob %q: %w", a, err)
				}
			}
			return nil
		}),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := newClient(apiFlag)
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			out := cmd.OutOrStdout()
			if all {
				names, err := c.RemoveMatching(ctx, "*")
				for _, n := range names {
					fmt.Fprintln(out, n)
				}
				return err
			}
			var errs []error
			for _, a := range args {
				if !isGlob(a) {
					if err := c.RemoveCamera(ctx, a); err != nil {
						if errors.Is(err, client.ErrUnreachable) {
							return err
						}
						errs = append(errs, err)
						continue
					}
					fmt.Fprintln(out, a)
					continue
				}
				// On a partial failure, names lists the cameras removed anyway.
				names, err := c.RemoveMatching(ctx, a)
				for _, n := range names {
					fmt.Fprintln(out, n)
				}
				switch {
				case errors.Is(err, client.ErrUnreachable):
					return err
				case err != nil:
					errs = append(errs, err)
				case len(names) == 0:
					errs = append(errs, fmt.Errorf("no cameras match %q", a))
				}
			}
			return errors.Join(errs...)
		},
	}
	addAPIFlag(cmd, &apiFlag)
	cmd.Flags().BoolVar(&all, "all", false, "remove every camera")
	return cmd
}

// isGlob reports whether s contains glob metacharacters.
func isGlob(s string) bool { return strings.ContainsAny(s, `*?[\`) }

func newConfigCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "config",
		Short: "Configuration commands",
		Args:  usageArgs(cobra.NoArgs),
	}
	var apiFlag string
	export := &cobra.Command{
		Use:   "export",
		Short: "Print the current state (including cameras added at run time) as a configuration file",
		Long: `Print the current state of the daemon in the configuration file format.
Every camera is written as its own element (count is not used) with the
settings it was created with; addresses and ONVIF ports that were assigned
automatically are not written. Save it to restart with the same cameras:

  camsim config export > camsim.yaml`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := newClient(apiFlag)
			if err != nil {
				return err
			}
			data, err := c.Config(cmd.Context())
			if err != nil {
				return err
			}
			_, err = cmd.OutOrStdout().Write(data)
			return err
		},
	}
	addAPIFlag(export, &apiFlag)
	cmd.AddCommand(export)
	return cmd
}
