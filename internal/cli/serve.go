package cli

import (
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/muniperez/munibot/internal/app"
	"github.com/muniperez/munibot/internal/config"
)

func addServeCommand(root *cobra.Command) {
	opts := app.Options{StateDir: app.DefaultStateDir}
	var debug bool
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the MuniBot daemon",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// The settings page edits the resolved file, so name it here
			// rather than relying on config.Load's own fallback.
			if !cmd.Flags().Changed("config") {
				opts.ConfigPath = os.Getenv(config.EnvConfigPath)
			}
			if debug {
				opts.Level = slog.LevelDebug
			}
			opts.Stdout = cmd.OutOrStdout()
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return app.Run(ctx, opts)
		},
	}
	f := cmd.Flags()
	f.StringVar(&opts.ConfigPath, "config", "", "config file (default $"+config.EnvConfigPath+")")
	f.StringVar(&opts.StateDir, "state-dir", opts.StateDir, "persistent state directory")
	f.StringVar(&opts.HealthAddr, "health-addr", "", "optional loopback address for unauthenticated /healthz and /readyz")
	f.BoolVar(&debug, "debug", false, "enable debug logging")
	root.AddCommand(cmd)
}
