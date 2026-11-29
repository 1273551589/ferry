package main

import (
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/sleep/ferry/internal/config"
	"github.com/sleep/ferry/internal/discovery"
	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/internal/proto"
	"github.com/sleep/ferry/internal/transport"
)

// resolvedTarget is everything needed to dial a peer.
type resolvedTarget struct {
	Addr     string
	PeerKey  []byte
	DeviceID proto.DeviceID
	Name     string
}

// resolveTarget turns a --to value into an address and a pinned key.
//
// Three forms are accepted, tried in this order:
//   - host:port with --peer-key (the explicit form, always works)
//   - a device name or id prefix found by discovery (needs the peer in the
//     trust file, since the pin comes from there)
//   - a bare address when exactly one trusted device claims it
//
// The trust store is the only source of a public key: discovery announces an id
// and a fingerprint prefix, which is enough to *look up* an entry but never
// enough to create one.
func resolveTarget(cfg config.Config, to, peerKeyHex string, waitSecs int) (resolvedTarget, error) {
	trust, err := loadTrust(trustPath(cfg))
	if err != nil {
		return resolvedTarget{}, err
	}
	if peerKeyHex != "" {
		pk, err := hex.DecodeString(peerKeyHex)
		if err != nil || len(pk) != 32 {
			return resolvedTarget{}, errs.ErrIdentity.WithHint("--peer-key must be 64 hex characters")
		}
		id := transport.DeviceIDOf(pk)
		name := ""
		if e, ok := trust.devices[hex.EncodeToString(id[:])]; ok {
			name = e.name
		}
		if !strings.Contains(to, ":") {
			// Without an address the caller is presumably going through a relay, where
			// the peer's key is the only thing that matters. Returning the key with an
			// empty address lets that path proceed; the direct path will fail later
			// with a clear "no address" from the dial.
			return resolvedTarget{PeerKey: pk, DeviceID: id, Name: name}, nil
		}
		return resolvedTarget{Addr: to, PeerKey: pk, DeviceID: id, Name: name}, nil
	}
	// Without an explicit key the peer must be found and trusted already.
	found, err := discoverAndMatch(cfg, to, waitSecs)
	if err != nil {
		return resolvedTarget{}, err
	}
	entry, ok := trust.devices[hex.EncodeToString(found.ID[:])]
	if !ok {
		return resolvedTarget{}, errs.ErrUnauthorized.WithHint(fmt.Sprintf(
			"%s is not in the trust file; run `ferry trust %s <public key>` first",
			found.Name, hex.EncodeToString(found.ID[:])))
	}
	var pk [32]byte
	copy(pk[:], entry.pk[:])
	addr := fmt.Sprintf("%s:%d", found.Addr, found.Port)
	return resolvedTarget{Addr: addr, PeerKey: pk[:], DeviceID: found.ID, Name: found.Name}, nil
}

// discoverAndMatch finds a device by name, id prefix, or address.
func discoverAndMatch(cfg config.Config, want string, waitSecs int) (discovery.Device, error) {
	idt, err := loadIdentity()
	if err != nil {
		return discovery.Device{}, err
	}
	ann := discovery.Announcement{
		Version: 1, DeviceID: deviceIDOfIdentity(idt), Name: cfg.Device.Name,
		Port: uint16(cfg.Network.ListenPort), Features: proto.FeatureResume, Platform: 1,
	}
	copy(ann.FPrefix[:], idt.DeviceID()[:8])
	reg := discovery.NewRegistry()
	if b, err := discovery.ListenBroadcast(cfg.Network.BroadcastPort, ann, func(d discovery.Device, s string) {
		reg.Observe(d, s)
	}); err == nil {
		defer b.Stop()
		_ = b.Probe()
		b.ProbeEvery(1500_000_000)
	}
	report := waitSecs * 4
	for i := 0; i < report; i++ {
		if d, ok := matchDevice(reg.List(), want); ok {
			return d, nil
		}
		sleepMillis(250)
	}
	return discovery.Device{}, errs.ErrNotFound.WithHint(fmt.Sprintf(
		"no device matching %q found in %ds; try `ferry devices` or pass host:port with --peer-key",
		want, waitSecs))
}

// matchDevice implements the name / id-prefix / address lookup.
func matchDevice(list []discovery.Device, want string) (discovery.Device, bool) {
	if want == "" {
		if len(list) == 1 {
			return list[0], true
		}
		return discovery.Device{}, false
	}
	lower := strings.ToLower(want)
	for _, d := range list {
		if strings.EqualFold(d.Name, want) {
			return d, true
		}
	}
	for _, d := range list {
		if strings.HasPrefix(hex.EncodeToString(d.ID[:]), lower) {
			return d, true
		}
	}
	for _, d := range list {
		if d.Addr == want || fmt.Sprintf("%s:%d", d.Addr, d.Port) == want {
			return d, true
		}
	}
	return discovery.Device{}, false
}
