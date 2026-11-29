package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/takiren/network-camsim/internal/client"
)

// Exit codes (docs/design.md, chapter 11).
const (
	exitOK          = 0
	exitError       = 1
	exitUsage       = 2
	exitUnreachable = 3
)

// usageError marks an error in the command line arguments.
type usageError struct{ err error }

func (e usageError) Error() string { return e.err.Error() }
func (e usageError) Unwrap() error { return e.err }

func usagef(format string, args ...any) error {
	return usageError{fmt.Errorf(format, args...)}
}

// usageArgs wraps a positional argument validator so that its errors are
// usage errors.
func usageArgs(v cobra.PositionalArgs) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if err := v(cmd, args); err != nil {
			return usageError{err}
		}
		return nil
	}
}

// exitCode maps the error of a command to the process exit code: 0 on
// success, 3 when the API cannot be reached, 2 for invalid arguments and 1
// for any other error.
func exitCode(err error) int {
	var ue usageError
	switch {
	case err == nil:
		return exitOK
	case errors.Is(err, client.ErrUnreachable):
		return exitUnreachable
	case errors.As(err, &ue):
		return exitUsage
	case strings.HasPrefix(err.Error(), "unknown command "):
		// Returned by cobra for an unknown subcommand; it has no type.
		return exitUsage
	default:
		return exitError
	}
}
