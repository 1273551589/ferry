// Command ferry-relay forwards encrypted bytes between two Ferry devices that
// cannot reach each other directly.
//
// It is deliberately small: no database, no user accounts, no file names. The
// only state it keeps is aggregate counters, which is what makes the
// zero-knowledge claim checkable rather than aspirational.
package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/relay"
)

func main() {
	if err := newRoot().Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
}

func newRoot() *cobra.Command {
	root := &cobra.Command{
		Use:           "ferry-relay",
		Short:         "Relay encrypted Ferry traffic between two devices",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddCommand(newServeCmd(), newIssueCmd(), newHealthcheckCmd())
	return root
}

func newServeCmd() *cobra.Command {
	var (
		udpAddr     string
		metricsAddr string
		secretFile  string
		maxSessions int
		jsonOut     bool
	)
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the relay",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var secret []byte
			switch {
			case secretFile != "":
				b, err := os.ReadFile(secretFile)
				if err != nil {
					return errs.ErrPerm.Wrap(err)
				}
				secret = trimSpace(b)
			case os.Getenv("FERRY_RELAY_SECRET") != "":
				secret = []byte(os.Getenv("FERRY_RELAY_SECRET"))
			default:
				return errs.ErrIdentity.WithHint("no secret: pass --secret-file or FERRY_RELAY_SECRET")
			}
			if len(secret) < 16 {
				return errs.ErrIdentity.WithHint("relay secret must be at least 16 bytes")
			}
			lim := relay.DefaultLimits()
			if maxSessions > 0 {
				lim.MaxSessions = maxSessions
			}
			auth := relay.NewHMACAuth(secret, lim)
			srv := &relay.Server{
				Relay:       relay.New(lim, auth),
				UDPAddr:     udpAddr,
				MetricsAddr: metricsAddr,
			}
			if os.Getenv("FERRY_RELAY_DEBUG") != "" {
				srv.DebugLog = func(line string) { fmt.Fprintln(os.Stderr, "[dbg] "+line) }
			}
			srv.OnSession = func(tokenID string, in, out int64, d time.Duration) {
				// Aggregate only: token label, byte counts, duration. No address, no
				// device id, no filename — the relay does not have them.
				fmt.Fprintf(os.Stderr, "session token=%s in=%d out=%d dur=%s\n",
					tokenID, in, out, d.Round(time.Millisecond))
			}
			if jsonOut {
				line, _ := json.Marshal(map[string]string{"udp": udpAddr, "metrics": metricsAddr})
				fmt.Println(string(line))
			}
			fmt.Fprintf(os.Stderr, "ferry-relay listening on %s/udp, metrics on %s\n", udpAddr, metricsAddr)

			ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			return srv.Serve(ctx)
		},
	}
	cmd.Flags().StringVar(&udpAddr, "listen", "0.0.0.0:4435", "UDP address for relay traffic")
	cmd.Flags().StringVar(&metricsAddr, "metrics", "0.0.0.0:4437", "HTTP address for /healthz and /metrics")
	cmd.Flags().StringVar(&secretFile, "secret-file", "", "file holding the token secret (or FERRY_RELAY_SECRET)")
	cmd.Flags().IntVar(&maxSessions, "max-sessions", 0, "override the concurrent session cap")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "print a machine-readable startup line")
	return cmd
}

func newIssueCmd() *cobra.Command {
	var (
		secretFile string
		label      string
	)
	cmd := &cobra.Command{
		Use:   "issue",
		Short: "Mint a token for one client",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var secret []byte
			if secretFile != "" {
				b, err := os.ReadFile(secretFile)
				if err != nil {
					return errs.ErrPerm.Wrap(err)
				}
				secret = trimSpace(b)
			} else if s := os.Getenv("FERRY_RELAY_SECRET"); s != "" {
				secret = []byte(s)
			} else {
				return errs.ErrIdentity.WithHint("no secret")
			}
			if label == "" {
				return errs.ErrIdentity.WithHint("--label names the client this token is for")
			}
			a := relay.NewHMACAuth(secret, relay.DefaultLimits())
			fmt.Fprintln(cmd.OutOrStdout(), a.Issue(label))
			return nil
		},
	}
	cmd.Flags().StringVar(&secretFile, "secret-file", "", "file holding the token secret")
	cmd.Flags().StringVar(&label, "label", "", "stable name for this client (goes in logs, not the secret)")
	return cmd
}

func newHealthcheckCmd() *cobra.Command {
	var addr string
	cmd := &cobra.Command{
		Use:   "healthcheck",
		Short: "Probe a running relay (used by the container healthcheck)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := relay.Healthcheck(addr); err != nil {
				return err
			}
			fmt.Fprintln(cmd.OutOrStdout(), "ok")
			return nil
		},
	}
	cmd.Flags().StringVar(&addr, "addr", "127.0.0.1:4437", "metrics endpoint to probe")
	return cmd
}

func trimSpace(b []byte) []byte {
	start, end := 0, len(b)
	for start < end && (b[start] == ' ' || b[start] == '\n' || b[start] == '\r' || b[start] == '\t') {
		start++
	}
	for end > start && (b[end-1] == ' ' || b[end-1] == '\n' || b[end-1] == '\r' || b[end-1] == '\t') {
		end--
	}
	return b[start:end]
}

var _ = hex.EncodeToString
