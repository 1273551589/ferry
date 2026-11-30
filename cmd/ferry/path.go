package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"time"

	"github.com/spf13/cobra"

	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/internal/proto"
	"github.com/sleep/ferry/internal/transport"
	"github.com/sleep/ferry/internal/transport/relayclient"
)

// newPathCmd shows how this machine would reach a peer right now.
//
// It runs the real race rather than reporting a guess: the value of the command
// is telling the user why a transfer is slow ("it is going through the relay")
// rather than just that it is.
func newPathCmd(g *globalFlags) *cobra.Command {
	var (
		verbose    bool
		stunSrv    string
		timeout    time.Duration
		peerKey    string
		relayAddr  string
		relayToken string
		punchAddr  string
	)
	cmd := &cobra.Command{
		Use:   "path <device>",
		Short: "Show how this machine reaches a peer",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := g.resolve()
			if err != nil {
				return err
			}
			trust, err := loadTrust(trustPath(cfg))
			if err != nil {
				return err
			}
			tcfg, idt, err := localDevice(cfg, trust)
			if err != nil {
				return err
			}
			// Resolve the target through the same path `send` uses, so the two
			// commands cannot disagree about who a name refers to.
			target, err := resolveTarget(cfg, args[0], peerKey, 3)
			if err != nil {
				return err
			}

			// What the local network looks like, which is what decides whether a
			// direct path is even conceivable.
			var mapped transport.MappedAddress
			socketErr := ""
			if c, err := listenUDP(":0"); err == nil {
				defer c.Close()
				m, err := transport.DiscoverMapping(c, stunSrv, 2*time.Second)
				if err != nil {
					socketErr = err.Error()
				} else {
					mapped = m
				}
			}

			sel := transport.NewPathSelector()
			sel.TotalTimeout = timeout
			var logs []transport.AttemptLog
			sel.OnAttempt = func(name string, ok bool, d time.Duration, aerr error) {
				logs = append(logs, transport.AttemptLog{Name: name, OK: ok, Took: d, Err: aerr})
			}
			// LAN and WAN are the same dial today: the transport has one direct path.
			// Relay is only offered when one is configured, because pretending a path
			// exists would make `ferry path` lie.
			// Build one attempt per usable path. The relay is only offered when one is
			// configured: showing a path the machine cannot take would make this
			// command lie, which is worse than showing fewer rows.
			var attempts []transport.Attempt
			if target.Addr != "" {
				attempts = append(attempts, transport.Attempt{
					Kind: proto.PathLAN, Name: "lan",
					Dial: func(ctx context.Context) (transport.Session, error) {
						return transport.Dial(ctx, target.Addr, tcfg, target.PeerKey)
					},
				})
			}
			if relayAddr != "" {
				attempts = append(attempts, transport.Attempt{
					Kind: proto.PathRelay, Name: "relay",
					Dial: func(ctx context.Context) (transport.Session, error) {
						peerID := target.DeviceID
						pk := target.PeerKey
						if len(pk) != 32 {
							return transport.Session{}, errs.ErrIdentity.WithHint("--peer-key is needed to probe the relay")
						}
						rconn, err := relayclient.Dial(ctx, relayclient.Config{
							Addr: relayAddr, Token: relayToken,
							LocalKey:    idt.PrivateKeyForRelay(),
							PeerPub:     pk,
							SessionHint: relayclient.SessionHint(tcfg.LocalDeviceID, peerID),
							Timeout:     10 * time.Second,
						})
						if err != nil {
							return transport.Session{}, err
						}
						return transport.Session{
							Peer: peerID, Conn: rconn, Path: proto.PathRelay,
							Close: rconn.Close, PeerName: target.Name,
						}, nil
					},
				})
			}
			// The WAN attempt punches a direct path and falls back to nothing: if it
			// fails the relay attempt (if any) still answers, and the selector keeps
			// whichever path is cheapest.
			if punchAddr != "" {
				attempts = append(attempts, transport.Attempt{
					Kind: proto.PathWAN, Name: "wan",
					Dial: func(ctx context.Context) (transport.Session, error) {
						peerAddr, err := net.ResolveUDPAddr("udp4", punchAddr)
						if err != nil {
							return transport.Session{}, errs.ErrNotFound.Wrap(err)
						}
						out, perr := transport.Punch(ctx, transport.PunchConfig{
							Bind:       "0.0.0.0:0",
							PeerPublic: peerAddr,
							Timeout:    transport.PunchTimeout,
						})
						if perr != nil {
							return transport.Session{}, perr
						}
						pk := target.PeerKey
						if len(pk) != 32 {
							_ = out.Socket.Close()
							return transport.Session{}, errs.ErrIdentity.WithHint("--peer-key is needed to punch")
						}
						sess, qerr := transport.QuicOver(ctx, out.Socket, out.Peer, pk, tcfg)
						if qerr != nil {
							_ = out.Socket.Close()
							return transport.Session{}, qerr
						}
						return sess, nil
					},
				})
			}
			if len(attempts) == 0 {
				return errs.ErrNotFound.WithHint("nothing to probe: pass host:port, --relay or --punch")
			}
			got, raceErr := sel.Race(context.Background(), target.DeviceID, attempts)
			if got.Session.Close != nil {
				defer got.Session.CloseNow()
			}

			if g.json {
				out := map[string]any{
					"peer":    hex.EncodeToString(target.DeviceID[:]),
					"addr":    target.Addr,
					"path":    got.Path.String(),
					"rtt_ms":  float64(got.RTT.Microseconds()) / 1000,
					"stun_ok": socketErr == "",
				}
				if mapped.IP != nil {
					out["public_addr"] = fmt.Sprintf("%s:%d", mapped.IP, mapped.Port)
				}
				if raceErr != nil {
					out["error"] = raceErr.Error()
				}
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(out)
			}

			fmt.Fprintf(cmd.OutOrStdout(), "peer  %s (%s)\n", target.Name, target.Addr)
			if mapped.IP != nil {
				fmt.Fprintf(cmd.OutOrStdout(), "local %s:%d (public, via STUN)\n", mapped.IP, mapped.Port)
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "local (no STUN answer: %s)\n", socketErr)
			}
			if raceErr != nil {
				fmt.Fprintf(cmd.OutOrStdout(), "path  none: %v\n", raceErr)
				return raceErr
			}
			fmt.Fprintf(cmd.OutOrStdout(), "path  %s  rtt %.1fms\n",
				got.Path.String(), float64(got.RTT.Microseconds())/1000)
			if verbose {
				fmt.Fprintln(cmd.OutOrStdout(), "attempts:")
				for _, l := range logs {
					status := "ok"
					if !l.OK {
						status = "fail"
						if l.Err != nil {
							status = l.Err.Error()
						}
					}
					fmt.Fprintf(cmd.OutOrStdout(), "  %-6s %8s  %s\n", l.Name, l.Took.Round(time.Millisecond), status)
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&verbose, "verbose", false, "show every attempt and its outcome")
	cmd.Flags().StringVar(&stunSrv, "stun", transport.DefaultSTUNServers[0], "STUN server to query for the local mapping")
	cmd.Flags().DurationVar(&timeout, "timeout", 5*time.Second, "how long to race paths")
	cmd.Flags().StringVar(&peerKey, "peer-key", "", "peer's Ed25519 public key, hex (with host:port)")
	cmd.Flags().StringVar(&relayAddr, "relay", "", "also probe this relay host:port")
	cmd.Flags().StringVar(&relayToken, "relay-token", "", "relay token for the probe")
	cmd.Flags().StringVar(&punchAddr, "punch", "", "punch a direct UDP path to this public address")
	return cmd
}

// listenUDP binds a UDP socket for the probe.
func listenUDP(addr string) (*net.UDPConn, error) {
	c, err := net.ListenPacket("udp4", addr)
	if err != nil {
		return nil, errs.ErrDiskIO.Wrap(err)
	}
	return c.(*net.UDPConn), nil
}
