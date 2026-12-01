// Package cli defines the munibot command tree.
package cli

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"
)

// newRootCmd builds a fresh root command. Each feature registers its
// commands with one line below.
func newRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:           "munibot",
		Short:         "Always-on, self-hosted semi-autonomous software engineer",
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	addVersionCommand(root)
	addSeedCommand(root)
	addServeCommand(root)

	return root
}

// Execute runs the munibot CLI and exits non-zero on failure.
func Execute() {
	if err := newRootCmd().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
