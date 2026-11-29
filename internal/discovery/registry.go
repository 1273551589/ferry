package discovery

import (
	"sync"
	"time"

	"github.com/sleep/ferry/internal/proto"
)

// Device is one peer seen on the network.
type Device struct {
	ID       proto.DeviceID
	Name     string
	Addr     string
	Port     int
	Platform uint8
	Features uint32
	FPrefix  [8]byte
	// Source records which mechanism found it: "mdns" or "broadcast". Both may
	// report the same device, and mDNS is preferred because it carries the most
	// reliable address.
	Source string
	// Trusted is filled in from the trust store by the caller, not by discovery.
	Trusted bool
	// LastSeen is when the device last announced itself.
	LastSeen time.Time
	// Online is derived from LastSeen during a sweep.
	Online bool
}

// OfflineAfter is how long a device stays "present" without announcing itself.
// mDNS answers are cached for 120s by convention, but Ferry re-announces every
// 30s, so one missed round is tolerated and two is not.
const OfflineAfter = 75 * time.Second

// Registry merges what the two mechanisms find.
//
// Merging is by device id, which is derived from the public key and therefore
// stable. A device seen over both mDNS and broadcast appears once, with mDNS
// winning the address because a broadcast reply's source IP can be a NAT
// address on some convoluted home networks.
type Registry struct {
	mu      sync.RWMutex
	devices map[proto.DeviceID]*Device
	// now is injectable so liveness can be tested without sleeping.
	now func() time.Time
}

// NewRegistry creates an empty registry.
func NewRegistry() *Registry {
	return &Registry{devices: map[proto.DeviceID]*Device{}, now: time.Now}
}

// Observe records a sighting. It returns the merged device.
func (r *Registry) Observe(d Device, source string) Device {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	existing, ok := r.devices[d.ID]
	if !ok {
		d.Source = source
		d.LastSeen = now
		d.Online = true
		stored := d
		r.devices[d.ID] = &stored
		return stored
	}
	// Prefer mDNS's address: broadcast replies carry the address the packet came
	// from, which is not always routable back.
	upgrade := existing.Source != "mdns" && source == "mdns"
	if upgrade || existing.Addr == "" {
		existing.Addr = d.Addr
		existing.Port = d.Port
	}
	if d.Name != "" {
		existing.Name = d.Name
	}
	if d.Features != 0 {
		existing.Features = d.Features
	}
	if d.FPrefix != ([8]byte{}) {
		existing.FPrefix = d.FPrefix
	}
	if d.Platform != 0 {
		existing.Platform = d.Platform
	}
	if upgrade {
		existing.Source = source
	}
	existing.LastSeen = now
	existing.Online = true
	return *existing
}

// List returns devices sorted by name, marking stale ones offline.
func (r *Registry) List() []Device {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	out := make([]Device, 0, len(r.devices))
	for _, d := range r.devices {
		d.Online = now.Sub(d.LastSeen) <= OfflineAfter
		out = append(out, *d)
	}
	// Insertion sort by name: the list is tiny and this avoids importing sort
	// semantics that would need a comparison on a struct with an array field.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && less(out[j], out[j-1]); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

func less(a, b Device) bool {
	if a.Name != b.Name {
		return a.Name < b.Name
	}
	return string(a.ID[:]) < string(b.ID[:])
}

// Online returns devices seen recently.
func (r *Registry) Online() []Device {
	var out []Device
	for _, d := range r.List() {
		if d.Online {
			out = append(out, d)
		}
	}
	return out
}

// Forget drops a device entirely, used when it is revoked.
func (r *Registry) Forget(id proto.DeviceID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.devices, id)
}

// Sweep drops devices that have been offline for longer than keep.
func (r *Registry) Sweep(keep time.Duration) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	removed := 0
	for id, d := range r.devices {
		if now.Sub(d.LastSeen) > keep {
			delete(r.devices, id)
			removed++
		}
	}
	return removed
}

// SetTrust marks a device as trusted. Discovery never decides trust itself: the
// trust store does, and this only mirrors its answer for display.
func (r *Registry) SetTrust(id proto.DeviceID, trusted bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if d, ok := r.devices[id]; ok {
		d.Trusted = trusted
	}
}
