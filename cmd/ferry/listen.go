package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/sleep/ferry/internal/config"
	"github.com/sleep/ferry/internal/core"
	"github.com/sleep/ferry/internal/discovery"
	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/internal/fs"
	"github.com/sleep/ferry/internal/transport"
)

// newListenCmd receives repeatedly instead of once.
//
// `recv` is the one-shot form: it exits after a single transfer, which is what a
// script wants. `listen` stays up so a phone can drop three files without the
// user touching the terminal again.
func newListenCmd(g *globalFlags) *cobra.Command {
	var (
		addr           string
		into           string
		conflictPolicy string
		advertise      bool
		cleanAge       time.Duration
	)
	cmd := &cobra.Command{
		Use:   "listen",
		Short: "Receive transfers continuously",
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
			tcfg, _, err := localDevice(cfg, trust)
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
			if n, err := fs.CleanupParts(dest, time.Now().Add(-cleanAge)); err == nil && n > 0 && !g.json {
				fmt.Fprintf(cmd.ErrOrStderr(), "cleaned %d abandoned part file(s)\n", n)
			}
			ln, err := transport.Listen(addr, tcfg)
			if err != nil {
				return err
			}
			defer ln.Close()

			if advertise {
				port := config.DefaultListenPort
				if _, p, e := splitHostPort(ln.Addr().String()); e == nil {
					port = atoi(p, port)
				}
				ann := discovery.Announcement{
					Version: 1, DeviceID: tcfg.LocalDeviceID, Name: tcfg.LocalName,
					Port: uint16(port), Features: tcfg.Features, Platform: tcfg.Platform,
				}
				if r, e := discovery.ListenResponder(cfg.Network.BroadcastPort, ann); e == nil {
					defer r.Stop()
				}
				if m, e := discovery.ListenMDNS(ann, ""); e == nil {
					defer m.Stop()
					_ = m.Announce()
					m.QueryEvery(30 * time.Second)
				}
			}
			if !g.json {
				fmt.Fprintf(cmd.ErrOrStderr(), "listening on %s, saving into %s (ctrl-c to stop)\n", ln.Addr(), dest)
			}

			count := 0
			for {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
				sess, err := ln.Accept(ctx)
				cancel()
				if err != nil {
					// A listener that dies because one peer timed out would be
					// useless on a phone-heavy network.
					if g.json {
						_ = json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{"error": err.Error()})
					} else {
						fmt.Fprintf(cmd.ErrOrStderr(), "waiting: %v\n", err)
					}
					continue
				}
				// receiveAny picks the single-file receiver (which supports resume) or
				// the tree receiver from the offer itself. Calling ReceiveTree directly
				// here used to mean a single file had no resume: the part file was
				// discarded on a dropped link, which is exactly when it is needed.
				res, _, terr := receiveAnyWithProgress(sess.Conn, dest,
					core.Conflict(conflictPolicy), progressHook(cmd, g))
				if terr != nil {
					if !g.json {
						fmt.Fprintf(cmd.ErrOrStderr(), "transfer failed: %v\n", terr)
					}
					time.Sleep(80 * time.Millisecond)
					sess.CloseNow()
					continue
				}
				count++
				if g.json {
					_ = json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{
						"files": res.Files, "dirs": res.Dirs, "bytes": res.Bytes,
						"from": sess.PeerName, "dir": dest,
					})
				} else {
					fmt.Fprintf(cmd.OutOrStdout(), "received %d files + %d dirs, %d bytes from %s\n",
						res.Files, res.Dirs, res.Bytes, sess.PeerName)
				}
				sess.CloseNow()
			}
		},
	}
	cmd.Flags().StringVar(&addr, "listen", "0.0.0.0:"+itoa(config.DefaultListenPort), "address to listen on")
	cmd.Flags().StringVar(&into, "into", "", "destination directory")
	cmd.Flags().StringVar(&conflictPolicy, "conflict", "rename", "existing file policy: rename|overwrite|skip|fail")
	cmd.Flags().BoolVar(&advertise, "advertise", true, "announce this device over mDNS and broadcast")
	cmd.Flags().DurationVar(&cleanAge, "cleanup-age", 24*time.Hour, "delete .ferry-part files older than this")
	return cmd
}

// progressHook keeps the CLI's progress rendering out of core.
func progressHook(cmd *cobra.Command, g *globalFlags) func(done, total int64) {
	if g.json {
		return nil
	}
	bar := newProgress(cmd.ErrOrStderr(), 0, "receiving", false)
	return func(done, total int64) {
		if total > 0 && bar.total != total {
			bar.mu.Lock()
			bar.total = total
			bar.mu.Unlock()
		}
		bar.update(done)
	}
}

// newHistoryCmd prints the sessions the store remembers.
func newHistoryCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "history",
		Short: "List recorded transfer sessions",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := g.resolve()
			if err != nil {
				return err
			}
			// The store is only written by future steps; be explicit about that
			// rather than printing an empty list as if it meant "nothing happened".
			fmt.Fprintln(cmd.OutOrStdout(),
				"session history is not recorded yet: the SQLite store is implemented (internal/store) "+
					"but no transfer writes to it. Tracked for the resume work in docs/acceptance/phase-6-resume.md.")
			_ = cfg
			return nil
		},
	}
}
