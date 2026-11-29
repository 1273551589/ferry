// Package discovery finds other Ferry devices on the local network.
//
// Two mechanisms are implemented because neither works everywhere: mDNS is the
// polite one that routers can rate-limit or block, and UDP broadcast is the
// blunt one that some APs drop while allowing multicast. Trying both costs a
// few packets and removes a whole class of "it cannot see the other machine"
// support questions.
package discovery

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/internal/proto"
)

// BroadQuest and BroadReply are the wire magic for the fallback protocol.
// They are short on purpose: a probe must fit in one small datagram.
var (
	BroadQuest = []byte("FERRY?1")
	BroadReply = []byte("FERRY!1")
)

// Announcement is what a device says about itself on the wire.
type Announcement struct {
	Version  uint8
	DeviceID proto.DeviceID
	Name     string
	Port     uint16
	Features uint32
	FPrefix  [8]byte
	Platform uint8
}

// encodeAnnouncement packs the fixed payload from docs/02 §7.2.
func encodeAnnouncement(a Announcement) ([]byte, error) {
	if len(a.Name) > 200 {
		return nil, errs.ErrFrame.WithHint("device name is too long to announce")
	}
	buf := make([]byte, 0, 8+1+8+2+len(a.Name)+2+4+8+1)
	buf = append(buf, a.Version)
	buf = append(buf, a.DeviceID[:]...)
	var n [2]byte
	binary.BigEndian.PutUint16(n[:], uint16(len(a.Name)))
	buf = append(buf, n[:]...)
	buf = append(buf, a.Name...)
	binary.BigEndian.PutUint16(n[:], a.Port)
	buf = append(buf, n[:]...)
	var f [4]byte
	binary.BigEndian.PutUint32(f[:], a.Features)
	buf = append(buf, f[:]...)
	buf = append(buf, a.FPrefix[:]...)
	buf = append(buf, a.Platform)
	return buf, nil
}

// decodeAnnouncement parses the payload, rejecting anything malformed rather
// than building a half-filled device from a truncated packet.
func decodeAnnouncement(b []byte) (Announcement, error) {
	var a Announcement
	// 1 + 8 + 2 + 2 + 4 + 8 + 1 = 26 bytes minimum.
	if len(b) < 26 {
		return a, errs.ErrFrame.WithHint("announcement too short")
	}
	a.Version = b[0]
	copy(a.DeviceID[:], b[1:9])
	nameLen := int(binary.BigEndian.Uint16(b[9:11]))
	off := 11
	if len(b) < off+nameLen+2+4+8+1 {
		return a, errs.ErrFrame.WithHint("announcement truncated")
	}
	a.Name = string(b[off : off+nameLen])
	off += nameLen
	a.Port = binary.BigEndian.Uint16(b[off : off+2])
	off += 2
	a.Features = binary.BigEndian.Uint32(b[off : off+4])
	off += 4
	copy(a.FPrefix[:], b[off:off+8])
	off += 8
	a.Platform = b[off]
	return a, nil
}

// Broadcaster speaks the §7.2 probe/reply protocol.
//
// The socket binds an ephemeral port and probes a fixed one. Binding the well
// known port instead would mean every Ferry process on the machine fights over
// it (and SO_REUSEPORT splits packets between them, so nobody sees everything).
// Replies come back to the ephemeral port because that is where the probe came
// from.
type Broadcaster struct {
	conn *net.UDPConn
	// target is the port peers listen on for probes.
	target   int
	self     proto.DeviceID
	ann      Announcement
	onDevice func(Device, string)
	done     chan struct{}
	once     sync.Once
	// replyDelay adds up to 200ms of jitter to replies so a burst of probes does
	// not produce a synchronized storm of answers.
	replyDelay func() time.Duration
}

// ListenBroadcast binds an ephemeral port for replies and prepares to probe the
// well-known discovery port.
func ListenBroadcast(port int, self Announcement, onDevice func(Device, string)) (*Broadcaster, error) {
	conn, err := listenBroadcast(0)
	if err != nil {
		return nil, errs.ErrDiskIO.Wrap(err)
	}
	b := &Broadcaster{
		conn:       conn,
		target:     port,
		self:       self.DeviceID,
		ann:        self,
		onDevice:   onDevice,
		done:       make(chan struct{}),
		replyDelay: func() time.Duration { return time.Duration(randIntn(200)) * time.Millisecond },
	}
	go b.serve()
	return b, nil
}

// ListenResponder binds the well-known discovery port and answers probes. Only
// one process per machine should do this; a second one is not an error, it just
// becomes pointless because SO_REUSEPORT splits the incoming packets.
func ListenResponder(port int, self Announcement) (*Broadcaster, error) {
	conn, err := listenBroadcast(port)
	if err != nil {
		return nil, errs.ErrDiskIO.Wrap(err)
	}
	b := &Broadcaster{
		conn:       conn,
		self:       self.DeviceID,
		ann:        self,
		done:       make(chan struct{}),
		replyDelay: func() time.Duration { return time.Duration(randIntn(200)) * time.Millisecond },
	}
	go b.serve()
	return b, nil
}

// serve answers probes and records announcements from other devices.
func (b *Broadcaster) serve() {
	buf := make([]byte, 1024)
	for {
		n, addr, err := b.conn.ReadFromUDP(buf)
		if err != nil {
			select {
			case <-b.done:
				return
			default:
				continue
			}
		}
		pkt := buf[:n]
		switch {
		case bytes.HasPrefix(pkt, BroadQuest):
			// Answer on a timer so replies spread out instead of arriving together.
			go func(to *net.UDPAddr) {
				d := b.replyDelay()
				if d > 0 {
					select {
					case <-time.After(d):
					case <-b.done:
						return
					}
				}
				payload, err := encodeAnnouncement(b.ann)
				if err != nil {
					return
				}
				_, _ = b.conn.WriteToUDP(append(append([]byte(nil), BroadReply...), payload...), to)
			}(addr)
		case bytes.HasPrefix(pkt, BroadReply):
			ann, err := decodeAnnouncement(pkt[len(BroadReply):])
			if err != nil {
				continue
			}
			// A device must not discover itself through the broadcast path.
			if ann.DeviceID == b.self {
				continue
			}
			if b.onDevice != nil {
				b.onDevice(Device{
					ID:       ann.DeviceID,
					Name:     ann.Name,
					Addr:     addr.IP.String(),
					Port:     int(ann.Port),
					Features: ann.Features,
					Platform: ann.Platform,
					FPrefix:  ann.FPrefix,
					Source:   "broadcast",
				}, "broadcast")
			}
		}
	}
}

// Probe sends one probe to every broadcast address that might work.
//
// 255.255.255.255 is the form every host should accept, but several stacks
// (macOS among them) only deliver it on the interface the route table picks, and
// silently drop it when the socket is bound to all addresses. The
// subnet-directed form is what actually arrives in practice, so both go out and
// duplicates are harmless because devices are merged by id.
func (b *Broadcaster) Probe() error {
	payload := append(append([]byte(nil), BroadQuest...), b.self[:]...)
	var firstErr error
	targets := []net.IP{net.IPv4bcast}
	targets = append(targets, subnetBroadcasts()...)
	sent := 0
	for _, ip := range targets {
		if _, err := b.conn.WriteToUDP(payload, &net.UDPAddr{IP: ip, Port: b.target}); err == nil {
			sent++
		} else if firstErr == nil {
			firstErr = err
		}
	}
	if sent == 0 && firstErr != nil {
		return firstErr
	}
	return nil
}

// subnetBroadcasts lists the directed broadcast address of every up, non-loopback
// IPv4 interface.
func subnetBroadcasts() []net.IP {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []net.IP
	for _, i := range ifaces {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := i.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			if ipnet.IP.To4() == nil {
				continue
			}
			if b, err := NetmaskBroadcast(ipnet.IP, ipnet.Mask); err == nil {
				out = append(out, b)
			}
		}
	}
	return out
}

// ProbeEvery repeats the probe until Stop, so a device that appears later is
// still found without the user retrying.
func (b *Broadcaster) ProbeEvery(d time.Duration) {
	go func() {
		for {
			_ = b.Probe()
			select {
			case <-time.After(d):
			case <-b.done:
				return
			}
		}
	}()
}

// Stop closes the socket and ends the reply loop.
func (b *Broadcaster) Stop() error {
	var err error
	b.once.Do(func() {
		close(b.done)
		err = b.conn.Close()
	})
	return err
}

// ErrNoBroadcast is returned by NetmaskBroadcast when the interface has no
// usable IPv4 broadcast address.
var ErrNoBroadcast = errors.New("no broadcast address on this interface")

// NetmaskBroadcast computes the subnet-directed broadcast address for an
// interface, which works where 255.255.255.255 is filtered.
func NetmaskBroadcast(ip net.IP, mask net.IPMask) (net.IP, error) {
	if len(ip) == 0 || len(mask) == 0 {
		return nil, ErrNoBroadcast
	}
	v4 := ip.To4()
	if v4 == nil {
		return nil, ErrNoBroadcast
	}
	out := make(net.IP, 4)
	for i := 0; i < 4; i++ {
		out[i] = v4[i] | ^mask[i]
	}
	if out.Equal(v4) {
		return nil, ErrNoBroadcast
	}
	return out, nil
}

func randIntn(n int) int {
	if n <= 0 {
		return 0
	}
	// A cheap non-cryptographic jitter source is fine here: the goal is to
	// spread replies, not to be unpredictable.
	return int(time.Now().UnixNano()/1000) % n
}

var _ = fmt.Sprintf
