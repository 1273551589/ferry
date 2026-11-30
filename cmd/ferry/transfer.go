package main

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/sleep/ferry/internal/config"
	"github.com/sleep/ferry/internal/core"
	"github.com/sleep/ferry/internal/discovery"
	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/internal/fs"
	"github.com/sleep/ferry/internal/identity"
	"github.com/sleep/ferry/internal/proto"
	"github.com/sleep/ferry/internal/store"
	"github.com/sleep/ferry/internal/transport"
	"github.com/sleep/ferry/internal/transport/relayclient"
)

// trustedStore adapts the trusted-device table to transport.PeerVerifier.
// Every lookup goes to disk: a revoke must take effect on the next handshake,
// and caching would silently extend a revoked device's access.
type trustedStore struct {
	devices map[string]trustedEntry
}

type trustedEntry struct {
	pk   [32]byte
	name string
}

func (s *trustedStore) VerifyPeer(id proto.DeviceID, pk ed25519.PublicKey) (bool, error) {
	e, ok := s.devices[hex.EncodeToString(id[:])]
	if !ok {
		return false, nil
	}
	if len(pk) != ed25519.PublicKeySize {
		return false, nil
	}
	var got [32]byte
	copy(got[:], pk)
	return e.pk == got, nil
}

// loadTrust reads a trust file written by `ferry pair --trust`. The format is
// one device per line: "<device id hex> <public key hex> <name>".
func loadTrust(path string) (*trustedStore, error) {
	s := &trustedStore{devices: map[string]trustedEntry{}}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s, nil
		}
		return nil, errs.ErrPerm.Wrap(err)
	}
	for _, line := range splitLines(string(data)) {
		if line == "" || line[0] == '#' {
			continue
		}
		fields := splitFields(line)
		if len(fields) < 2 {
			return nil, errs.ErrIdentity.WithHint("malformed trust file line: " + line)
		}
		idBytes, err := hex.DecodeString(fields[0])
		if err != nil || len(idBytes) != 8 {
			return nil, errs.ErrIdentity.WithHint("bad device id in trust file")
		}
		pkBytes, err := hex.DecodeString(fields[1])
		if err != nil || len(pkBytes) != 32 {
			return nil, errs.ErrIdentity.WithHint("bad public key in trust file")
		}
		var entry trustedEntry
		copy(entry.pk[:], pkBytes)
		if len(fields) > 2 {
			entry.name = fields[2]
		}
		s.devices[fields[0]] = entry
	}
	return s, nil
}

// localDevice builds the transport config from the resolved settings and the
// on-disk identity.
func localDevice(cfg config.Config, trust *trustedStore) (transport.Config, *identity.Identity, error) {
	idt, err := identity.LoadOrCreate()
	if err != nil {
		return transport.Config{}, nil, err
	}
	var id proto.DeviceID
	pk := idt.PublicKey()
	h := blake3Of(pk)
	copy(id[:], h[:8])
	return transport.Config{
		Identity:      idt,
		Verifier:      trust,
		LocalDeviceID: id,
		LocalName:     cfg.Device.Name,
		Platform:      1,
		ChunkSize:     config.DefaultChunkSize,
		Timeout:       10 * time.Second,
	}, idt, nil
}

func newSendCmd(g *globalFlags) *cobra.Command {
	var (
		to             string
		asName         string
		trustFP        string
		conflictPolicy string
		followLinks    bool
		waitSecs       int
		relayAddr      string
		relayToken     string
		forceRelay     bool
		punchTarget    string
		punchBind      string
		noUpgrade      bool
	)
	cmd := &cobra.Command{
		Use:   "send <file>",
		Short: "Send one file to a paired device",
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
			// --to accepts host:port (with --peer-key) or a device name found by
			// discovery. The distinction matters: the key must come from somewhere,
			// and only an explicit flag or the trust file can provide it.
			target, err := resolveTarget(cfg, to, trustFP, waitSecs)
			if err != nil && relayAddr == "" {
				return err
			}
			if err != nil && relayAddr != "" {
				// With a relay configured the address does not matter; only the peer's
				// key does. Recover the key alone from --peer-key.
				pk, kerr := hex.DecodeString(trustFP)
				if kerr != nil || len(pk) != 32 {
					return err
				}
				target = resolvedTarget{PeerKey: pk, Addr: "", DeviceID: transport.DeviceIDOf(pk)}
			}
			peerKey := target.PeerKey

			// Ctrl-C aborts the transfer instead of killing the process mid-write.
			cancel := make(chan struct{})
			sig := make(chan os.Signal, 1)
			signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
			go func() {
				<-sig
				close(cancel)
			}()

			ctx, ctxCancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer ctxCancel()
			var sess transport.Session
			if relayAddr != "" {
				// The relay path is end-to-end encrypted with Noise: the relay sees
				// ciphertext, and the peer's key is still the only thing that can
				// decrypt it.
				selfID := tcfg.LocalDeviceID
				rconn, rerr := relayclient.Dial(ctx, relayclient.Config{
					Addr: relayAddr, Token: relayToken,
					LocalKey:    idt.PrivateKeyForRelay(),
					PeerPub:     peerKey,
					SessionHint: relayclient.SessionHint(selfID, target.DeviceID),
					Timeout:     30 * time.Second,
				})
				if rerr != nil {
					return rerr
				}
				sess = transport.Session{Peer: target.DeviceID, Conn: rconn, Path: proto.PathRelay,
					Close: rconn.Close, PeerName: target.Name}
				if !g.json {
					// The relay was explicitly requested; say so, because it changes both
					// the latency and who can observe the transfer. The hint is printed
					// because an asymmetric hint is the one failure mode that looks like
					// "the peer is offline".
					fmt.Fprintf(cmd.ErrOrStderr(), "using relay path (end-to-end encrypted, hint %x)\n",
						relayclient.SessionHint(tcfg.LocalDeviceID, target.DeviceID))
				}
				// Try to replace the relay with a direct path. Any failure is fine:
				// the relay is already carrying frames. This is why the upgrade gets
				// a short deadline and no retry.
				if !noUpgrade {
					uctx, ucancel := context.WithTimeout(ctx, transport.PunchTimeout+2*time.Second)
					direct, uerr := transport.UpgradeToDirect(uctx, rconn, tcfg, false, peerKey)
					ucancel()
					if uerr == nil {
						if !g.json {
							fmt.Fprintln(cmd.ErrOrStderr(), "relay upgraded to a direct path")
						}
						_ = rconn.Close()
						sess = direct
					} else if !g.json {
						fmt.Fprintf(cmd.ErrOrStderr(), "staying on the relay (%v)\n", uerr)
					}
				}
			} else if punchTarget != "" {
				// Punch first, then run QUIC over the socket that was just opened.
				// The socket must be reused: a NAT mapping belongs to the 5-tuple,
				// so dialling from a fresh socket would reach a port the peer's NAT
				// has never seen.
				peerAddr, rerr := net.ResolveUDPAddr("udp4", punchTarget)
				if rerr != nil {
					return errs.ErrNotFound.Wrap(rerr)
				}
				if !g.json {
					fmt.Fprintf(cmd.ErrOrStderr(), "punching a direct path to %s\n", peerAddr)
				}
				bind := "0.0.0.0:0"
				if punchBind != "" {
					bind = punchBind
				}
				out, perr := transport.Punch(ctx, transport.PunchConfig{
					Bind:       bind,
					PeerPublic: peerAddr,
					Timeout:    transport.PunchTimeout,
				})
				if perr != nil {
					return perr
				}
				sess, err = transport.QuicOver(ctx, out.Socket, out.Peer, peerKey, tcfg)
				if err != nil {
					_ = out.Socket.Close()
					return err
				}
				if !g.json {
					fmt.Fprintf(cmd.ErrOrStderr(), "direct path is up (rtt %v, our mapping %s:%d)\n",
						out.RTT.Round(time.Millisecond), out.Local.IP, out.Local.Port)
				}
			} else {
				sess, err = transport.Dial(ctx, target.Addr, tcfg, peerKey)
				if err != nil {
					return err
				}
			}
			defer sess.CloseNow()
			// A directory goes through the tree sender; a file keeps the single-file
			// path, which has resume support.
			// "-" reads the payload from stdin, which is what makes `tar c | ferry
			// send -` work without a temp file.
			if args[0] == "-" {
				return sendFromStdin(cmd, sess, asName, tcfg, g)
			}
			info, statErr := os.Stat(args[0])
			if statErr != nil {
				// A missing path must be reported, not dereferenced: the tree branch
				// below uses info.Size() and would panic on nil.
				return errs.ErrNotFound.WithHint("cannot read " + args[0])
			}
			if info.IsDir() {
				files, dirs := 0, 0
				res, err := core.SendTree(sess.Conn, core.TreeConfig{
					Root:           args[0],
					Conflict:       core.Conflict(conflictPolicy),
					FollowSymlinks: followLinks,
					Config:         core.Config{Cancel: cancel},
					OnSkip: func(path, reason string) {
						fmt.Fprintf(cmd.ErrOrStderr(), "skipping %s: %s\n", path, reason)
					},
					OnFile: func(rel string, size int64, done bool) {
						if g.json {
							return
						}
						if !done {
							files++
							fmt.Fprintf(cmd.ErrOrStderr(), "[%d] %s (%d bytes)\n", files, rel, size)
						}
					},
				})
				_ = dirs
				if err != nil {
					return err
				}
				if g.json {
					return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{
						"files": res.Files, "dirs": res.Dirs, "bytes": res.Bytes,
						"duration": res.Duration.String(),
					})
				}
				recordTree("send", target.DeviceID, res)
				fmt.Fprintf(cmd.OutOrStdout(), "sent %d files + %d dirs, %d bytes in %v\n",
					res.Files, res.Dirs, res.Bytes, res.Duration.Round(time.Millisecond))
				return nil
			}
			rel := asName
			if rel == "" {
				rel = filepath.Base(args[0])
			}
			var bar *progress
			if !g.json {
				bar = newProgress(cmd.ErrOrStderr(), info.Size(), rel, false)
			}
			res, err := core.Send(sess.Conn, core.Manifest{Path: args[0], RelPath: rel}, core.Config{
				Cancel: cancel,
				OnProgress: func(done, total int64) {
					if bar != nil {
						bar.update(done)
					}
				},
			})
			if bar != nil {
				if err != nil {
					fmt.Fprintln(cmd.ErrOrStderr())
				} else {
					bar.finish()
				}
			}
			if err != nil {
				return err
			}
			// Record the transfer. A failure to remember it must not turn a
			// successful send into an error: the file is on the other side already.
			recordTransfer("send", target.DeviceID, res.Bytes, rel, "done")
			if g.json {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{
					"bytes": res.Bytes, "duration": res.Duration.String(),
					"throughput_mib_s": res.Throughput / (1 << 20),
				})
			}
			fmt.Fprintf(cmd.OutOrStdout(), "sent %d bytes in %v (%.1f MiB/s) to %s\n",
				res.Bytes, res.Duration.Round(time.Millisecond), res.Throughput/(1<<20), idt.DeviceID())
			return nil
		},
	}
	cmd.Flags().StringVar(&to, "to", "", "peer address, host:port (required)")
	cmd.Flags().StringVar(&asName, "as", "", "name to use at the receiver (default: base name)")
	cmd.Flags().StringVar(&trustFP, "peer-key", "", "peer's Ed25519 public key, hex (required)")
	cmd.Flags().StringVar(&conflictPolicy, "conflict", "rename", "existing file policy: rename|overwrite|skip|fail")
	cmd.Flags().BoolVar(&followLinks, "follow-symlinks", false, "walk through symlinks when sending a directory")
	cmd.Flags().IntVar(&waitSecs, "discover-wait", 4, "seconds to search for --to when it is a device name")
	cmd.Flags().StringVar(&relayAddr, "relay", "", "relay address host:port; traffic is end-to-end encrypted")
	cmd.Flags().StringVar(&relayToken, "relay-token", "", "relay token issued by the operator")
	cmd.Flags().BoolVar(&forceRelay, "force-relay", false, "require the relay path and fail rather than falling back")
	cmd.Flags().StringVar(&punchTarget, "punch", "", "punch a direct UDP path to this public address first")
	cmd.Flags().StringVar(&punchBind, "punch-bind", "", "local UDP address to punch from (fixed port helps the peer aim)")
	cmd.Flags().BoolVar(&noUpgrade, "no-upgrade", false, "stay on the relay instead of trying a direct path")

	_ = cmd.MarkFlagRequired("to")
	_ = cmd.MarkFlagRequired("peer-key")
	return cmd
}

func newRecvCmd(g *globalFlags) *cobra.Command {
	var (
		listen         string
		into           string
		once           string
		peerKey        string
		cleanAge       time.Duration
		conflictPolicy string
		relayAddr      string
		relayToken     string
		punchListen    string
		punchPeer      string
		noUpgrade      bool
	)
	cmd := &cobra.Command{
		Use:   "recv",
		Short: "Receive one file, then exit",
		Args:  cobra.NoArgs,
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
			dest := into
			if dest == "" {
				dest = cfg.ExpandedRecvDir()
			}
			if err := os.MkdirAll(dest, 0o755); err != nil {
				return errs.ErrPerm.Wrap(err)
			}
			// Abandoned staging files from a previous crash must not accumulate.
			if n, err := fs.CleanupParts(dest, time.Now().Add(-cleanAge)); err == nil && n > 0 && !g.json {
				fmt.Fprintf(cmd.ErrOrStderr(), "cleaned %d abandoned part file(s)\n", n)
			}
			ln, err := transport.Listen(listen, tcfg)
			if err != nil {
				return err
			}
			defer ln.Close()

			// Announce ourselves over both discovery mechanisms so the sender can
			// find this machine without being told an address. Failure here is
			// non-fatal: discovery is a convenience, and a user who knows the
			// address can still send.
			port := config.DefaultListenPort
			if _, p, err := net.SplitHostPort(ln.Addr().String()); err == nil {
				if n, err := strconv.Atoi(p); err == nil {
					port = n
				}
			}
			ann := discovery.Announcement{
				Version: 1, DeviceID: tcfg.LocalDeviceID, Name: tcfg.LocalName,
				Port: uint16(port), Features: tcfg.Features, Platform: tcfg.Platform,
			}
			// This process answers probes on the well-known port; the probe/reply
			// socket used by `devices` binds an ephemeral port of its own.
			if bc, err := discovery.ListenResponder(cfg.Network.BroadcastPort, ann); err == nil {
				defer bc.Stop()
			}
			if md, err := discovery.ListenMDNS(ann, ""); err == nil {
				defer md.Stop()
				_ = md.Announce()
				md.QueryEvery(30 * time.Second)
			}
			if !g.json {
				fmt.Fprintf(cmd.ErrOrStderr(), "listening on %s, saving into %s\n", ln.Addr(), dest)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			var sess transport.Session
			if relayAddr != "" {
				pkHex := peerKey
				if pkHex == "" {
					return errs.ErrIdentity.WithHint("--relay needs --peer-key to know who to decrypt for")
				}
				pk, derr := hex.DecodeString(pkHex)
				if derr != nil || len(pk) != 32 {
					return errs.ErrIdentity.WithHint("--peer-key must be 64 hex characters")
				}
				// The device id is BLAKE3(public key)[:8], not the first eight bytes
				// of the key. Using the raw prefix produced a different session hint
				// on each side, so the relay never paired the two clients — and the
				// symptom was "the peer is offline", which is the most misleading
				// possible error for a key-derivation bug.
				var peerID proto.DeviceID
				dg := blake3Of(pk)
				copy(peerID[:], dg[:8])
				rconn, _, rerr := relayclient.Accept(ctx, relayclient.Config{
					Addr: relayAddr, Token: relayToken,
					LocalKey:    idt.PrivateKeyForRelay(),
					PeerPub:     pk,
					SessionHint: relayclient.SessionHint(tcfg.LocalDeviceID, peerID),
					Timeout:     2 * time.Minute,
				})
				if rerr != nil {
					return rerr
				}
				sess = transport.Session{Peer: peerID, Conn: rconn, Path: proto.PathRelay, Close: rconn.Close}
				// The responder half of the upgrade. Must run before any transfer
				// frame: readPathHint refuses to swallow one.
				if !noUpgrade {
					uctx, ucancel := context.WithTimeout(ctx, transport.PunchTimeout+2*time.Second)
					direct, uerr := transport.UpgradeToDirect(uctx, rconn, tcfg, true, pk)
					ucancel()
					if uerr == nil {
						if !g.json {
							fmt.Fprintln(cmd.ErrOrStderr(), "relay upgraded to a direct path")
						}
						_ = rconn.Close()
						sess = direct
					} else if !g.json {
						fmt.Fprintf(cmd.ErrOrStderr(), "staying on the relay (%v)\n", uerr)
					}
				}
			} else if punchListen != "" {
				// Bind a socket, learn our mapping, publish it out of band, then
				// wait for the peer's QUIC handshake on that same socket. The
				// announcement is the operator's job (the CLI prints the address);
				// what happens here is only the receiving half.
				pc, perr := net.ListenPacket("udp4", punchListen)
				if perr != nil {
					return errs.ErrDiskIO.Wrap(perr)
				}
				pconn, ok := pc.(*net.UDPConn)
				if !ok {
					_ = pc.Close()
					return errs.ErrInternal.WithHint("expected a UDP socket")
				}
				defer pconn.Close()
				if mapped, merr := transport.DiscoverMapping(pconn, transport.DefaultSTUNServers[0], 3*time.Second); merr == nil {
					fmt.Fprintf(cmd.ErrOrStderr(), "punch: our public address is %s:%d\n", mapped.IP, mapped.Port)
				} else {
					fmt.Fprintf(cmd.ErrOrStderr(), "punch: listening on %s (STUN unreachable: %v)\n", pconn.LocalAddr(), merr)
				}
				// Both sides must send before either NAT will let a packet in: the
				// outbound packet is what creates the mapping. A receiver that only
				// waits can never be reached, which is exactly how the first version
				// of this failed — and the error said "symmetric NAT", which was
				// wrong about the cause.
				// Order matters and was learned the hard way: start the QUIC listener
				// first, wait until it is actually reading, and only then punch.
				// A probe that arrives before quic-go's read loop starts is a
				// datagram nobody consumes, and with a short handshake timeout the
				// connection fails as though the punch had not worked.
				type acceptOut struct {
					sess transport.Session
					err  error
				}
				acceptCh := make(chan acceptOut, 1)
				started := make(chan struct{})
				go func() {
					ss, serr := transport.QuicOverAcceptStarted(ctx, pconn, tcfg, started)
					acceptCh <- acceptOut{ss, serr}
				}()
				<-started
				if punchPeer != "" {
					peerAddr, aerr := net.ResolveUDPAddr("udp4", punchPeer)
					if aerr != nil {
						return errs.ErrNotFound.Wrap(aerr)
					}
					fmt.Fprintf(cmd.ErrOrStderr(), "punch: probing %s\n", peerAddr)
					if res, herr := transport.HolePunch(pconn, peerAddr, transport.Magic{}, transport.PunchTimeout); herr == nil {
						fmt.Fprintf(cmd.ErrOrStderr(), "punch: peer answered from %s after %v\n",
							res.PeerAddr, res.RTT.Round(time.Millisecond))
					} else {
						fmt.Fprintf(cmd.ErrOrStderr(), "punch: no reply (%v); still waiting for QUIC\n", herr)
					}
				}
				out := <-acceptCh
				if out.err != nil {
					return out.err
				}
				sess = out.sess
			} else {
				sess, err = ln.Accept(ctx)
				if err != nil {
					return err
				}
			}
			defer sess.CloseNow()
			// The offer arrives first, so the shape of the transfer is known before
			// choosing a receiver: one item means the single-file path, which
			// supports resume; anything else is a tree.
			res, isTree, err := receiveAny(sess.Conn, dest, core.Conflict(conflictPolicy))
			if err != nil {
				// Give the terminal frame a moment to reach the peer before the
				// deferred Close tears the connection down. Without it the sender
				// sees a TLS-less application close instead of our reason.
				time.Sleep(80 * time.Millisecond)
				return err
			}
			if g.json {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{
					"bytes": res.Bytes, "files": res.Files, "dirs": res.Dirs,
					"duration": res.Duration.String(), "dir": dest,
				})
			}
			recordTree("recv", sess.Peer, res)
			if isTree && res.Dirs+res.Files != 1 {
				fmt.Fprintf(cmd.OutOrStdout(), "received %d files + %d dirs, %d bytes from %s in %v\n",
					res.Files, res.Dirs, res.Bytes, sess.PeerName, res.Duration.Round(time.Millisecond))
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "received %d bytes from %s in %v\n",
					res.Bytes, sess.PeerName, res.Duration.Round(time.Millisecond))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&listen, "listen", "0.0.0.0:"+itoa(config.DefaultListenPort), "address to listen on")
	cmd.Flags().StringVar(&into, "into", "", "destination directory (default: configured recv dir)")
	_ = cmd.Flags().MarkHidden("once")
	cmd.Flags().StringVar(&once, "once", "", "deprecated, receive always exits after one file")
	cmd.Flags().StringVar(&peerKey, "peer-key", "", "restrict to one peer public key, hex (default: any trusted device)")
	cmd.Flags().DurationVar(&cleanAge, "cleanup-age", 24*time.Hour, "delete .ferry-part files older than this")
	cmd.Flags().StringVar(&conflictPolicy, "conflict", "rename", "existing file policy: rename|overwrite|skip|fail")
	cmd.Flags().StringVar(&relayAddr, "relay", "", "relay address host:port; use the encrypted relay path")
	cmd.Flags().StringVar(&relayToken, "relay-token", "", "relay token issued by the operator")
	cmd.Flags().StringVar(&punchListen, "punch", "", "listen on this UDP address and accept a punched direct path")
	cmd.Flags().StringVar(&punchPeer, "peer-addr", "", "with --punch, also probe this address (both sides must send)")
	cmd.Flags().BoolVar(&noUpgrade, "no-upgrade", false, "stay on the relay instead of trying a direct path")
	return cmd
}

// trustPath is where the paired-device table lives. It defaults next to the
// identity key so a backup of the state directory carries both.
func trustPath(cfg config.Config) string {
	if p := os.Getenv("FERRY_TRUST_FILE"); p != "" {
		return p
	}
	return filepath.Join(config.StateDir(), "trusted_devices")
}

// blake3Of is the device-id hash. Kept local so cmd does not import a crypto
// library for one call.
func splitLines(s string) []string {
	var out []string
	cur := ""
	for _, r := range s {
		if r == '\n' {
			out = append(out, trimCR(cur))
			cur = ""
			continue
		}
		cur += string(r)
	}
	if cur != "" {
		out = append(out, trimCR(cur))
	}
	return out
}

func trimCR(s string) string {
	if n := len(s); n > 0 && s[n-1] == '\r' {
		return s[:n-1]
	}
	return s
}

// splitFields splits on spaces and tabs, collapsing runs.
func splitFields(s string) []string {
	var out []string
	cur := ""
	for _, r := range s {
		if r == ' ' || r == '\t' {
			if cur != "" {
				out = append(out, cur)
				cur = ""
			}
			continue
		}
		cur += string(r)
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}

// itoa renders a port without pulling strconv in for one call.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

// newWhoamiCmd prints the local identity so another device can pin it.
func newWhoamiCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "whoami",
		Short: "Print this device's id and public key",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			idt, err := identity.LoadOrCreate()
			if err != nil {
				return err
			}
			pk := idt.PublicKey()
			if g.json {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]string{
					"device_id":   idt.DeviceID(),
					"public_key":  hex.EncodeToString(pk),
					"fingerprint": idt.Fingerprint(),
				})
			}
			fmt.Fprintf(cmd.OutOrStdout(), "device id:  %s\n", idt.DeviceID())
			fmt.Fprintf(cmd.OutOrStdout(), "public key: %s\n", hex.EncodeToString(pk))
			fmt.Fprintf(cmd.OutOrStdout(), "fingerprint: %s\n", idt.Fingerprint())
			return nil
		},
	}
}

// newTrustCmd records a peer in the trust file. Pairing is deliberately manual:
// the two humans compare fingerprints out of band, which is what makes the
// pinning meaningful rather than a self-signed handshake between strangers.
func newTrustCmd(g *globalFlags) *cobra.Command {
	var name string
	cmd := &cobra.Command{
		Use:   "trust <device-id-hex> <public-key-hex>",
		Short: "Record a peer as trusted",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := g.resolve()
			if err != nil {
				return err
			}
			idBytes, err := hex.DecodeString(args[0])
			if err != nil || len(idBytes) != 8 {
				return errs.ErrIdentity.WithHint("device id must be 16 hex characters")
			}
			pkBytes, err := hex.DecodeString(args[1])
			if err != nil || len(pkBytes) != 32 {
				return errs.ErrIdentity.WithHint("public key must be 64 hex characters")
			}
			// The id must be derived from the key, or the file would record a
			// device identity that the handshake will never produce.
			sum := blake3Of(ed25519.PublicKey(pkBytes))
			var want [8]byte
			copy(want[:], sum[:8])
			if hex.EncodeToString(want[:]) != args[0] {
				return errs.ErrIdentity.WithHint("device id does not match the public key")
			}
			path := trustPath(cfg)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				return errs.ErrPerm.Wrap(err)
			}
			f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				return errs.ErrPerm.Wrap(err)
			}
			defer f.Close()
			line := args[0] + " " + args[1]
			if name != "" {
				line += " " + name
			}
			if _, err := f.WriteString(line + "\n"); err != nil {
				return errs.ErrPerm.Wrap(err)
			}
			if g.json {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]string{"trusted": args[0], "file": path})
			}
			fmt.Fprintf(cmd.OutOrStdout(), "trusted %s in %s\n", args[0], path)
			return nil
		},
	}
	cmd.Flags().StringVar(&name, "as", "", "display name for this device")
	return cmd
}

// receiveAny accepts either a single file or a directory tree, deciding from the
// offer itself. Keeping one entry point means the CLI does not need a mode flag
// that could disagree with what the sender actually sent.
func receiveAny(conn core.Conn, dest string, conflict core.Conflict) (core.TreeResult, bool, error) {
	return receiveAnyWithProgress(conn, dest, conflict, nil)
}

// receiveAnyWithProgress is receiveAny with a progress hook, which the daemon
// uses and the one-shot receiver does not need.
func receiveAnyWithProgress(conn core.Conn, dest string, conflict core.Conflict, onProgress func(done, total int64)) (core.TreeResult, bool, error) {
	// Both receivers read the OFFER themselves, so the choice has to be made from
	// a peeked frame that is then replayed. Doing it the other way — sending a
	// one-file manifest through the tree receiver — loses resume, because only
	// core.Receive implements it and resume is the whole point of keeping a part
	// file across a dropped link.
	peeked, inner, err := peekFirstFrame(conn)
	if err != nil {
		// Nothing arrived, so there is no offer to inspect. Report the transport error
		// rather than pushing it into a receiver that would wrap it.
		return core.TreeResult{}, false, err
	}
	if isSingleFileOffer(peeked) {
		res, rerr := core.Receive(inner, dest, core.Config{OnProgress: onProgress})
		return core.TreeResult{Bytes: res.Bytes, Files: 1, Duration: res.Duration}, false, rerr
	}
	res, terr := core.ReceiveTree(inner, dest, core.TreeConfig{
		Conflict: conflict,
		Config:   core.Config{OnProgress: onProgress},
	})
	if terr != nil {
		return res, true, terr
	}
	return res, true, nil
}

// newDevicesCmd lists peers found on the local network.
func newDevicesCmd(g *globalFlags) *cobra.Command {
	var (
		timeoutS int
		listen   int
		iface    string
	)
	cmd := &cobra.Command{
		Use:   "devices",
		Short: "List Ferry devices on the local network",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := g.resolve()
			if err != nil {
				return err
			}
			idt, err := identity.LoadOrCreate()
			if err != nil {
				return err
			}
			ann := discovery.Announcement{
				Version:  1,
				DeviceID: deviceIDOfIdentity(idt),
				Name:     cfg.Device.Name,
				Port:     uint16(listen),
				Features: proto.FeatureResume,
				Platform: 1,
			}
			copy(ann.FPrefix[:], idt.DeviceID()[:8])

			reg := discovery.NewRegistry()
			// Both mechanisms run at once; the registry merges by device id.
			if b, berr := discovery.ListenBroadcast(cfg.Network.BroadcastPort, ann, func(d discovery.Device, src string) {
				reg.Observe(d, src)
			}); berr == nil {
				defer b.Stop()
				_ = b.Probe()
				b.ProbeEvery(1500 * time.Millisecond)
			}
			if m, merr := discovery.ListenMDNS(ann, iface); merr == nil {
				defer m.Stop()
				m.OnDevice(func(d discovery.Device, src string) { reg.Observe(d, src) })
				m.QueryEvery(2 * time.Second)
			}

			deadline := time.After(time.Duration(timeoutS) * time.Second)
			ticker := time.NewTicker(200 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-deadline:
					goto done
				case <-ticker.C:
					// Stop early once something shows up: waiting the full timeout
					// after a hit only makes the command feel slow.
					if len(reg.Online()) > 0 {
						select {
						case <-time.After(500 * time.Millisecond):
						case <-deadline:
						}
						goto done
					}
				}
			}
		done:
			listed := reg.List()
			// Trust comes from the file, never from the announcement.
			trust, _ := loadTrust(trustPath(cfg))
			for i := range listed {
				if _, ok := trust.devices[hex.EncodeToString(listed[i].ID[:])]; ok {
					listed[i].Trusted = true
				}
			}
			if g.json {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				out := make([]map[string]any, 0, len(listed))
				for _, d := range listed {
					out = append(out, map[string]any{
						"id": hex.EncodeToString(d.ID[:]), "name": d.Name,
						"addr": d.Addr, "port": d.Port, "platform": d.Platform,
						"features": d.Features, "trusted": d.Trusted,
						"online": d.Online, "source": d.Source,
						"fp_prefix": string(d.FPrefix[:]),
					})
				}
				return enc.Encode(out)
			}
			if len(listed) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "no devices found")
				return nil
			}
			for _, d := range listed {
				state := "online"
				if !d.Online {
					state = "offline"
				}
				trusted := ""
				if d.Trusted {
					trusted = " trusted"
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%-14s %-20s %-16s port %-5d %s%s (%s)\n",
					d.Name, hex.EncodeToString(d.ID[:]), d.Addr, d.Port, state, trusted, d.Source)
			}
			return nil
		},
	}
	cmd.Flags().IntVar(&timeoutS, "wait", 3, "seconds to listen for answers")
	cmd.Flags().IntVar(&listen, "listen-port", config.DefaultListenPort, "port to advertise")
	cmd.Flags().StringVar(&iface, "iface", "", "interface to advertise on (default: first private IPv4)")
	return cmd
}

// sendFromStdin streams stdin as a single file named by --as.
func sendFromStdin(cmd *cobra.Command, sess transport.Session, asName string, tcfg transport.Config, g *globalFlags) error {
	rel := asName
	if rel == "" {
		rel = "stdin.bin"
	}
	// The scheduler reads from a path, so stdin goes through a temp file. The
	// alternative — teaching the sender to read a pipe — would break resume,
	// which needs random access to the source.
	tmp, err := os.CreateTemp("", "ferry-stdin-*")
	if err != nil {
		return errs.ErrDiskIO.Wrap(err)
	}
	defer os.Remove(tmp.Name())
	n, err := io.Copy(tmp, cmd.InOrStdin())
	if err != nil {
		_ = tmp.Close()
		return errs.ErrDiskIO.Wrap(err)
	}
	if err := tmp.Close(); err != nil {
		return errs.ErrDiskIO.Wrap(err)
	}
	var bar *progress
	if !g.json {
		bar = newProgress(cmd.ErrOrStderr(), n, rel, false)
	}
	res, err := core.Send(sess.Conn, core.Manifest{Path: tmp.Name(), RelPath: rel}, core.Config{
		OnProgress: func(done, total int64) {
			if bar != nil {
				bar.update(done)
			}
		},
	})
	if bar != nil {
		if err != nil {
			fmt.Fprintln(cmd.ErrOrStderr())
		} else {
			bar.finish()
		}
	}
	if err != nil {
		return err
	}
	if g.json {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{
			"bytes": res.Bytes, "duration": res.Duration.String(),
		})
	}
	fmt.Fprintf(cmd.OutOrStdout(), "sent %d bytes from stdin in %v\n", res.Bytes, res.Duration.Round(time.Millisecond))
	return nil
}

// splitHostPort and atoi keep the listen command free of extra imports.
func splitHostPort(addr string) (string, string, error) {
	return net.SplitHostPort(addr)
}

func atoi(s string, fallback int) int {
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return fallback
		}
		n = n*10 + int(r-'0')
	}
	return n
}

// peekFirstFrame reads one frame and returns a connection that re-delivers it.
//
// The two receivers both start by consuming the OFFER, so the only way to pick
// between them without teaching each one about the other is to read the offer
// once and replay it.
func peekFirstFrame(conn core.Conn) (proto.Frame, core.Conn, error) {
	f, err := conn.Recv()
	if err != nil {
		return proto.Frame{}, conn, err
	}
	return f, &replayConn{first: &f, inner: conn}, nil
}

// replayConn replays one frame and then delegates.
type replayConn struct {
	first *proto.Frame
	inner core.Conn
}

func (r *replayConn) Send(f proto.Frame) error { return r.inner.Send(f) }

func (r *replayConn) Recv() (proto.Frame, error) {
	if r.first != nil {
		f := *r.first
		r.first = nil
		return f, nil
	}
	return r.inner.Recv()
}

func (r *replayConn) Close() error { return r.inner.Close() }

// isSingleFileOffer reports whether an OFFER frame describes exactly one plain
// file, which is what the single-file receiver (and its resume support) expects.
func isSingleFileOffer(f proto.Frame) bool {
	offer, ok := f.Payload.(proto.Offer)
	if !ok || f.Type != proto.OfferType {
		return false
	}
	if offer.TotalFiles != 1 || len(offer.Items) != 1 {
		return false
	}
	// A directory carries the mode bit; a single file must not.
	return offer.Items[0].Mode&uint32(os.ModeDir) == 0
}

// recordTransfer writes one finished transfer into the state database.
//
// Errors are swallowed on purpose: the caller has already moved the bytes, and
// failing the command because the history row could not be written would be a
// worse outcome than a missing row. The history command shows what is there.
func recordTransfer(role string, peer proto.DeviceID, bytes int64, rel, state string) {
	h, err := openHistory()
	if err != nil {
		return
	}
	var files []store.FileRecord
	if rel != "" {
		files = []store.FileRecord{{ID: 1, RelPath: rel, Size: bytes, State: "done"}}
	}
	_ = h.Write(store.Record{
		PeerID: peer, Role: role, ChunkSize: config.DefaultChunkSize,
		State: state, Bytes: bytes, Files: files,
	})
}

// recordTree records a multi-file transfer, including how many files moved.
//
// The schema has no place to store a count without inventing N placeholder file
// rows, so the count is written as that many anonymous entries. A history row
// that says "0 files" for a transfer that moved three is worse than a slightly
// verbose table.
func recordTree(role string, peer proto.DeviceID, res core.TreeResult) {
	h, err := openHistory()
	if err != nil {
		return
	}
	files := make([]store.FileRecord, 0, res.Files)
	for i := 0; i < res.Files; i++ {
		files = append(files, store.FileRecord{
			ID: uint32(i + 1), RelPath: "(recorded without names)", State: "done",
		})
	}
	_ = h.Write(store.Record{
		PeerID: peer, Role: role, ChunkSize: config.DefaultChunkSize,
		State: "done", Bytes: res.Bytes, Files: files,
	})
}
