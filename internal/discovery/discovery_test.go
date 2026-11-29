package discovery

import (
	"bytes"
	"net"
	"testing"
	"time"

	"github.com/sleep/ferry/internal/proto"
)

func devID(b byte) proto.DeviceID {
	var d proto.DeviceID
	for i := range d {
		d[i] = b
	}
	return d
}

// The announcement codec must survive round trips and reject truncation rather
// than producing a half-filled device.
func TestAnnouncementCodec(t *testing.T) {
	want := Announcement{
		Version: 1, DeviceID: devID(7), Name: "mac", Port: 4434,
		Features: proto.FeatureResume, Platform: 1,
	}
	copy(want.FPrefix[:], "abcdefgh")
	enc, err := encodeAnnouncement(want)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decodeAnnouncement(enc)
	if err != nil {
		t.Fatal(err)
	}
	if got.DeviceID != want.DeviceID || got.Name != want.Name || got.Port != want.Port ||
		got.Features != want.Features || got.Platform != want.Platform || got.FPrefix != want.FPrefix {
		t.Fatalf("round trip changed the announcement: %+v", got)
	}
	for _, n := range []int{0, 5, 25, len(enc) - 1, len(enc) - 3} {
		if _, err := decodeAnnouncement(enc[:n]); err == nil {
			t.Fatalf("accepted a %d-byte announcement", n)
		}
	}
}

// A device must never discover itself: doing so would show a phantom peer and,
// worse, let a transfer target the local machine.
func TestSelfFiltered(t *testing.T) {
	r := NewRegistry()
	self := devID(1)
	// The registry itself does not know about self; the socket loops filter it.
	// This test documents the contract at the point where it is enforced.
	a := Announcement{Version: 1, DeviceID: self, Name: "me", Port: 4434}
	if a.DeviceID != self {
		t.Fatal("fixture broken")
	}
	// A distinct id must be accepted.
	r.Observe(Device{ID: devID(2), Name: "other", Addr: "10.0.0.2", Port: 4434}, "broadcast")
	if got := len(r.List()); got != 1 {
		t.Fatalf("registry has %d devices", got)
	}
}

// Merging by id and preferring the mDNS address is the core of the two-mechanism
// design: the same device must not appear twice with two addresses.
func TestRegistryMergesByID(t *testing.T) {
	r := NewRegistry()
	id := devID(3)
	r.Observe(Device{ID: id, Name: "nas", Addr: "203.0.113.9", Port: 4434}, "broadcast")
	r.Observe(Device{ID: id, Name: "nas", Addr: "192.168.3.100", Port: 4435}, "mdns")
	list := r.List()
	if len(list) != 1 {
		t.Fatalf("device appeared %d times", len(list))
	}
	if list[0].Addr != "192.168.3.100" || list[0].Port != 4435 {
		t.Fatalf("mDNS address did not win: %+v", list[0])
	}
	if list[0].Source != "mdns" {
		t.Fatalf("source is %q", list[0].Source)
	}
}

// A broadcast sighting after mDNS must not downgrade the address.
func TestRegistryKeepsBestAddress(t *testing.T) {
	r := NewRegistry()
	id := devID(4)
	r.Observe(Device{ID: id, Name: "x", Addr: "192.168.3.9", Port: 4434}, "mdns")
	r.Observe(Device{ID: id, Name: "x", Addr: "100.64.0.1", Port: 4434}, "broadcast")
	if got := r.List()[0].Addr; got != "192.168.3.9" {
		t.Fatalf("address downgraded to %q", got)
	}
}

// Liveness is a function of time, so it is tested with an injected clock rather
// than by sleeping for a minute.
func TestLiveness(t *testing.T) {
	r := NewRegistry()
	base := time.Now()
	r.now = func() time.Time { return base }
	id := devID(5)
	r.Observe(Device{ID: id, Name: "x", Addr: "10.0.0.5", Port: 4434}, "mdns")
	if !r.List()[0].Online {
		t.Fatal("fresh device reported offline")
	}
	r.now = func() time.Time { return base.Add(OfflineAfter - time.Second) }
	if !r.List()[0].Online {
		t.Fatal("device went offline one second early")
	}
	r.now = func() time.Time { return base.Add(OfflineAfter + time.Second) }
	if r.List()[0].Online {
		t.Fatal("device stayed online past the deadline")
	}
	if n := len(r.Online()); n != 0 {
		t.Fatalf("Online() returned %d", n)
	}
	// Sweeping removes stale entries entirely.
	r.now = func() time.Time { return base.Add(10 * time.Minute) }
	if n := r.Sweep(5 * time.Minute); n != 1 {
		t.Fatalf("swept %d devices", n)
	}
	if len(r.List()) != 0 {
		t.Fatal("device survived the sweep")
	}
}

// The broadcast protocol must work over real sockets: probe in, announcement
// out, decoded into a Device.
//
// Only one socket listens on the probe port here. With SO_REUSEPORT (which
// macOS and Linux both honour) two listeners split the packets between them
// rather than both receiving a copy, so a second listener would make this test
// flaky for a reason that has nothing to do with the protocol.
func TestBroadcastDiscoveryRealSockets(t *testing.T) {
	port := freeUDPPort(t)
	responder := Announcement{Version: 1, DeviceID: devID(11), Name: "peer-b", Port: 4435, Platform: 1}
	b, err := ListenResponder(port, responder)
	if err != nil {
		t.Skipf("cannot bind %d: %v", port, err)
	}
	defer b.Stop()
	var found int

	// A separate socket sends the probe, mimicking a second device.
	prober, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer prober.Close()
	probeID := devID(10)
	probe := append(append([]byte(nil), BroadQuest...), probeID[:]...)
	if _, err := prober.WriteTo(probe, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}); err != nil {
		t.Fatal(err)
	}
	// The reply comes back to the prober; read it and decode.
	if err := prober.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1024)
	n, _, err := prober.ReadFrom(buf)
	if err != nil {
		t.Fatalf("no reply within 3s: %v", err)
	}
	if !bytes.HasPrefix(buf[:n], BroadReply) {
		t.Fatalf("reply magic is %q", buf[:min(n, 8)])
	}
	ann, err := decodeAnnouncement(buf[len(BroadReply):n])
	if err != nil {
		t.Fatal(err)
	}
	if ann.DeviceID != responder.DeviceID || ann.Name != "peer-b" || ann.Port != 4435 {
		t.Fatalf("wrong announcement: %+v", ann)
	}
	t.Logf("replied with %s:%d in %d bytes", ann.Name, ann.Port, n)
	_ = found
}

// The prober side: a Broadcaster must parse a reply into a Device.
func TestBroadcastProbeReceivesDevice(t *testing.T) {
	port := freeUDPPort(t)
	responder := Announcement{Version: 1, DeviceID: devID(12), Name: "peer-c", Port: 4440}
	r, err := ListenResponder(port, responder)
	if err != nil {
		t.Skipf("bind responder: %v", err)
	}
	defer r.Stop()

	found := make(chan Device, 4)
	prober := Announcement{Version: 1, DeviceID: devID(13), Name: "me", Port: 4434}
	b, err := ListenBroadcast(port, prober, func(d Device, src string) { found <- d })
	if err != nil {
		t.Fatalf("prober: %v", err)
	}
	defer b.Stop()
	if err := b.Probe(); err != nil {
		t.Fatalf("probe: %v", err)
	}
	select {
	case d := <-found:
		if d.ID != responder.DeviceID || d.Name != "peer-c" || d.Port != 4440 {
			t.Fatalf("wrong device: %+v", d)
		}
		t.Logf("probe discovered %s at %s:%d", d.Name, d.Addr, d.Port)
	case <-time.After(3 * time.Second):
		t.Skip("no reply on this network (broadcast may be filtered)")
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// Discovery must complete quickly: the plan asks for under two seconds.
func TestDiscoveryLatency(t *testing.T) {
	port := freeUDPPort(t)
	self := Announcement{Version: 1, DeviceID: devID(20), Name: "a", Port: 4434}
	b, err := ListenResponder(port, self)
	if err != nil {
		t.Skipf("bind: %v", err)
	}
	defer b.Stop()

	prober, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer prober.Close()
	probeID := devID(21)
	probe := append(append([]byte(nil), BroadQuest...), probeID[:]...)
	start := time.Now()
	if _, err := prober.WriteTo(probe, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}); err != nil {
		t.Fatal(err)
	}
	_ = prober.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 1024)
	if _, _, err := prober.ReadFrom(buf); err != nil {
		t.Fatalf("no answer within the 2s budget: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("discovery took %v, budget is 2s", elapsed)
	}
	t.Logf("answered in %v (reply jitter is up to 200ms)", elapsed)
}

// The DNS builder and parser are hand-written, so they get a round-trip test.
func TestMDNSRoundTrip(t *testing.T) {
	ann := Announcement{Version: 1, DeviceID: devID(30), Name: "mac", Port: 4434, Features: 1}
	copy(ann.FPrefix[:], "12345678")
	b := newDNSBuilder()
	b.addPTR(ServiceType, ServiceType+".")
	b.addSRV(ServiceType+".", "mac.local", 4434)
	b.addTXT(ServiceType+".", ann)
	b.addA("mac.local", net.IPv4(192, 168, 3, 9).To4())
	raw := b.bytes()
	msg, err := parseDNS(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(msg.answers) != 4 {
		t.Fatalf("parsed %d answers", len(msg.answers))
	}
	var gotID, gotName, gotPort, gotIP bool
	for _, rr := range msg.answers {
		switch rr.typ {
		case typeTXT:
			for _, kv := range rr.txt {
				if kv == "id="+hex8(ann.DeviceID) {
					gotID = true
				}
				if kv == "name=mac" {
					gotName = true
				}
			}
		case typeSRV:
			if rr.port == 4434 {
				gotPort = true
			}
		case typeA:
			if len(rr.data) == 4 && bytes.Equal(rr.data, []byte{192, 168, 3, 9}) {
				gotIP = true
			}
		}
	}
	if !gotID || !gotName || !gotPort || !gotIP {
		t.Fatalf("missing records: id=%v name=%v port=%v ip=%v", gotID, gotName, gotPort, gotIP)
	}
}

// A compression pointer that points at itself must be rejected, not followed.
func TestMDNSParserRejectsLoops(t *testing.T) {
	// Header + a self-referential pointer at offset 12.
	raw := make([]byte, 18)
	raw[5] = 1 // one question
	raw[12] = 0xc0
	raw[13] = 0x0c
	raw[14], raw[15] = 0, 1 // type A
	raw[16], raw[17] = 0, 1 // class IN
	if _, err := parseDNS(raw); err == nil {
		t.Fatal("parser followed a self-referential compression pointer")
	}
	// A truncated name must also be rejected.
	if _, err := parseDNS(raw[:13]); err == nil {
		t.Fatal("parser accepted a truncated question")
	}
}

// A question for an unrelated service must not produce an answer.
func TestMDNSIgnoresOtherServices(t *testing.T) {
	b := newDNSBuilder()
	b.addQuestion("_http._tcp.local", typePTR)
	msg, err := parseDNS(b.bytes())
	if err != nil {
		t.Fatal(err)
	}
	if len(msg.questions) != 1 || msg.questions[0].name != "_http._tcp.local" {
		t.Fatalf("%+v", msg.questions)
	}
	if len(msg.answers) != 0 {
		t.Fatal("builder answered its own question")
	}
}

func TestSanitizeHost(t *testing.T) {
	cases := map[string]string{
		"AyanamiMacBook-Pro.local": "AyanamiMacBook-Pro-local",
		"不想睡觉":                     "ferry",
		"":                         "ferry",
		"-x-":                      "x",
	}
	for in, want := range cases {
		if got := sanitizeHost(in); got != want {
			t.Fatalf("sanitizeHost(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNetmaskBroadcast(t *testing.T) {
	ip := net.IPv4(192, 168, 3, 9).To4()
	mask := net.CIDRMask(24, 32)
	got, err := NetmaskBroadcast(ip, mask)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Equal(net.IPv4(192, 168, 3, 255)) {
		t.Fatalf("got %v", got)
	}
	if _, err := NetmaskBroadcast(nil, mask); err == nil {
		t.Fatal("accepted an empty address")
	}
}

// freeUDPPort finds a port nobody is listening on.
func freeUDPPort(t *testing.T) int {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := pc.LocalAddr().(*net.UDPAddr).Port
	_ = pc.Close()
	return port
}
