package main

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/sleep/ferry/internal/buildinfo"
	"github.com/sleep/ferry/internal/config"
)

// globalFlags holds every flag shared across subcommands.
//
// The string fields are plain values because pflag binds to *string; they are
// converted into config.Overrides pointers only when actually set, so that
// "flag absent" stays distinguishable from "flag set to empty".
type globalFlags struct {
	json       bool
	configPath string
	name       string
	logLevel   string
	logFormat  string
}

// overrides converts the flag values into config overrides.
func (g *globalFlags) overrides() *config.Overrides {
	ov := &config.Overrides{}
	set := false
	if g.name != "" {
		ov.DeviceName = &g.name
		set = true
	}
	if g.logLevel != "" {
		ov.LogLevel = &g.logLevel
		set = true
	}
	if g.logFormat != "" {
		ov.LogFormat = &g.logFormat
		set = true
	}
	if !set {
		return nil
	}
	return ov
}

// resolve loads the configuration, honouring --config.
func (g *globalFlags) resolve() (config.Config, error) {
	explicit := g.configPath != ""
	return config.Load(g.configPath, explicit, nil, g.overrides())
}

func newRootCmd() *cobra.Command {
	g := &globalFlags{}
	root := &cobra.Command{
		Use:   "ferry",
		Short: "Move files between your own devices",
		Long: `Ferry sends files between your own machines — over the LAN when possible,
through a relay when not — with resumable, end-to-end encrypted transfers.`,
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	root.PersistentFlags().BoolVar(&g.json, "json", false, "output machine-readable JSON")
	root.PersistentFlags().StringVar(&g.configPath, "config", "", "config file (default "+config.DefaultPath()+")")
	root.PersistentFlags().StringVar(&g.name, "name", "", "device name override")
	root.PersistentFlags().StringVar(&g.logLevel, "log-level", "", "debug|info|warn|error")
	root.PersistentFlags().StringVar(&g.logFormat, "log-format", "", "text|json")

	root.AddCommand(
		newVersionCmd(g),
		newConfigCmd(g),
		newSendCmd(g),
		newRecvCmd(g),
		newWhoamiCmd(g),
		newTrustCmd(g),
		newDevicesCmd(g),
		newListenCmd(g),
		newHistoryCmd(g),
		newWebCmd(g),
		newPathCmd(g),
	)
	return root
}

// newVersionCmd implements `ferry version`.
func newVersionCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print version and build information",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			info := buildinfo.Get()
			if g.json {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(info)
			}
			fmt.Fprintln(cmd.OutOrStdout(), "ferry "+info.Short())
			fmt.Fprintf(cmd.OutOrStdout(), "protocol v%d · built %s · %s\n",
				info.Proto, info.BuildTime, info.GoVersion)
			return nil
		},
	}
}

// newConfigCmd implements `ferry config <path|show|validate>`.
func newConfigCmd(g *globalFlags) *cobra.Command {
	c := &cobra.Command{
		Use:   "config",
		Short: "Inspect and validate configuration",
		Args:  cobra.NoArgs,
	}

	c.AddCommand(&cobra.Command{
		Use:   "path",
		Short: "Print the config file path in use",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			p := g.configPath
			if p == "" {
				p = config.DefaultPath()
			}
			fmt.Fprintln(cmd.OutOrStdout(), p)
			return nil
		},
	})

	c.AddCommand(&cobra.Command{
		Use:   "show",
		Short: "Print the resolved configuration (secrets redacted)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := g.resolve()
			if err != nil {
				return err
			}
			cfg = cfg.Redacted()
			out := cmd.OutOrStdout()
			if g.json {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(cfg)
			}
			printConfig(out, cfg)
			return nil
		},
	})

	c.AddCommand(&cobra.Command{
		Use:   "validate",
		Short: "Validate the configuration and exit",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if _, err := g.resolve(); err != nil {
				return err
			}
			if g.json {
				fmt.Fprintln(cmd.OutOrStdout(), `{"ok":true}`)
			} else {
				fmt.Fprintln(cmd.OutOrStdout(), "ok")
			}
			return nil
		},
	})

	return c
}

// printConfig renders the human-readable form, one setting per line so it can
// be diffed against a config file.
func printConfig(w io.Writer, c config.Config) {
	fmt.Fprintf(w, "[device]\nname = %q\n\n", c.Device.Name)
	fmt.Fprintf(w, "[network]\n")
	fmt.Fprintf(w, "listen_port = %d\n", c.Network.ListenPort)
	fmt.Fprintf(w, "web_port = %d\n", c.Network.WebPort)
	fmt.Fprintf(w, "broadcast_port = %d\n", c.Network.BroadcastPort)
	fmt.Fprintf(w, "prefer_quic = %t\n", c.Network.PreferQUIC)
	fmt.Fprintf(w, "max_parallel_files = %d\n", c.Network.MaxParallel)
	fmt.Fprintf(w, "max_streams_per_file = %d\n\n", c.Network.MaxStreamsFile)
	fmt.Fprintf(w, "[recv]\n")
	fmt.Fprintf(w, "dir = %q\n", c.Recv.Dir)
	fmt.Fprintf(w, "auto_accept_trusted = %t\n", c.Recv.AutoAccept)
	fmt.Fprintf(w, "conflict = %q\n\n", c.Recv.Conflict)
	fmt.Fprintf(w, "[relay]\n")
	fmt.Fprintf(w, "url = %q\n", c.Relay.URL)
	fmt.Fprintf(w, "token = %q\n", c.Relay.Token)
	fmt.Fprintf(w, "auto_use = %t\n", c.Relay.AutoUse)
	fmt.Fprintf(w, "timeout = %q\n\n", c.Relay.Timeout.Duration())
	fmt.Fprintf(w, "[log]\n")
	fmt.Fprintf(w, "level = %q\n", c.Log.Level)
	fmt.Fprintf(w, "format = %q\n", c.Log.Format)
}
