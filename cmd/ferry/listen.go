package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/sleep/ferry/internal/config"
	"github.com/sleep/ferry/internal/core"
	"github.com/sleep/ferry/internal/discovery"
	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/internal/fs"
	"github.com/sleep/ferry/internal/store"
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
					// Three cases, and treating them as one is a busy loop: a closed
					// listener returns the same error immediately and forever, which
					// measured at 1.78 million iterations per second of pure CPU.
					if errors.Is(err, net.ErrClosed) || errors.Is(err, context.Canceled) {
						return err
					}
					if errors.Is(err, errs.ErrTimeout) {
						// An ordinary timeout: a peer connected and went away. On a
						// phone-heavy network this is the common case, so keep waiting
						// without a delay.
						if g.json {
							_ = json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{"error": err.Error()})
						} else {
							fmt.Fprintf(cmd.ErrOrStderr(), "waiting: %v\n", err)
						}
						continue
					}
					// Anything else might be permanent. Back off so a broken listener
					// logs rather than spins.
					if !g.json {
						fmt.Fprintf(cmd.ErrOrStderr(), "accept failed: %v (retrying in 200ms)\n", err)
					}
					select {
					case <-time.After(200 * time.Millisecond):
					case <-cmd.Context().Done():
						return cmd.Context().Err()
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
				recordTree("recv", sess.Peer, res)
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

// newHistoryCmd prints the recent transfers recorded in the state database.
func newHistoryCmd(g *globalFlags) *cobra.Command {
	var (
		limit int
		prune time.Duration
	)
	cmd := &cobra.Command{
		Use:   "history",
		Short: "List recent transfers",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if _, err := g.resolve(); err != nil {
				return err
			}
			h, err := openHistory()
			if err != nil {
				return err
			}
			if prune > 0 {
				n, perr := h.Prune(prune)
				if perr != nil {
					return perr
				}
				if !g.json {
					fmt.Fprintf(cmd.ErrOrStderr(), "pruned %d session(s) older than %s\n", n, prune)
				}
			}
			list, err := h.Recent(limit)
			if err != nil {
				return err
			}
			if g.json {
				out := make([]map[string]any, 0, len(list))
				for _, e := range list {
					out = append(out, map[string]any{
						"session": e.SessionID, "role": e.Role, "peer": e.PeerID,
						"state": e.State, "bytes": e.Bytes, "files": e.FileCount,
						"at": e.CreatedAt.Format(time.RFC3339),
					})
				}
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(out)
			}
			if len(list) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "no transfers recorded yet")
				return nil
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%-18s %-5s %-18s %-10s %10s %5s  %s\n",
				"SESSION", "DIR", "PEER", "STATE", "BYTES", "FILES", "WHEN")
			for _, e := range list {
				fmt.Fprintf(cmd.OutOrStdout(), "%-18s %-5s %-18s %-10s %10d %5d  %s\n",
					e.SessionID[:16], e.Role, e.PeerID, e.State, e.Bytes, e.FileCount,
					e.CreatedAt.Format("2006-01-02 15:04"))
			}
			return nil
		},
	}
	cmd.Flags().IntVar(&limit, "limit", 20, "how many transfers to show")
	cmd.Flags().DurationVar(&prune, "prune", 0, "delete records older than this first")
	return cmd
}

// openHistory opens the state database for recording. A failure here is not fatal
// to a transfer: the file matters more than the memory of it.
func openHistory() (*store.History, error) {
	dir := config.StateDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, errs.ErrPerm.Wrap(err)
	}
	s, err := store.Open(filepath.Join(dir, "state.db"))
	if err != nil {
		return nil, err
	}
	return store.NewHistory(s), nil
}
