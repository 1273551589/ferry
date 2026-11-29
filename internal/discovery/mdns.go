package discovery

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/sleep/ferry/internal/errs"
	"github.com/sleep/ferry/internal/proto"
)

// ServiceType is the mDNS service Ferry registers and browses.
const ServiceType = "_ferry._udp.local"

// mdnsAddr is the standard multicast group for local service discovery.
var mdnsAddr = &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}

// dnsType values used by the minimal resolver below.
const (
	typeA    = 1
	typeTXT  = 16
	typeAAAA = 28
	typeSRV  = 33
	typePTR  = 12
	classIN  = 1
	// Cache-flush bit, allowed on answers we ignore.
	classMask = 0x7fff
)

// Advertiser registers this device over mDNS and answers PTR/SRV/TXT queries.
//
// The DNS packet handling is written out rather than pulled from a library: the
// subset needed here is four record types and one service, and a hand-written
// encoder makes the exact bytes auditable against docs/02 §7.1.
type Advertiser struct {
	conn     *net.UDPConn
	ann      Announcement
	host     string
	ip       net.IP
	done     chan struct{}
	once     sync.Once
	mu       sync.Mutex
	onDevice func(Device, string)
	self     proto.DeviceID
}

// ListenMDNS joins the mDNS group on the given interface ("0.0.0.0" for all)
// and starts answering queries for this device.
func ListenMDNS(ann Announcement, iface string) (*Advertiser, error) {
	conn, err := net.ListenMulticastUDP("udp4", nil, mdnsAddr)
	if err != nil {
		return nil, errs.ErrDiskIO.Wrap(err)
	}
	_ = conn.SetReadBuffer(64 << 10)
	ip := localIPv4(iface)
	a := &Advertiser{
		conn: conn,
		ann:  ann,
		host: sanitizeHost(ann.Name),
		ip:   ip,
		done: make(chan struct{}),
		self: ann.DeviceID,
	}
	go a.serve()
	return a, nil
}

// OnDevice sets the callback used for devices seen in mDNS answers.
func (a *Advertiser) OnDevice(fn func(Device, string)) {
	a.mu.Lock()
	a.onDevice = fn
	a.mu.Unlock()
}

// serve reads queries and unsolicited announcements.
func (a *Advertiser) serve() {
	buf := make([]byte, 9000)
	for {
		n, addr, err := a.conn.ReadFromUDP(buf)
		if err != nil {
			select {
			case <-a.done:
				return
			default:
				continue
			}
		}
		msg, err := parseDNS(buf[:n])
		if err != nil {
			continue
		}
		// Answer questions about our service.
		for _, q := range msg.questions {
			if strings.EqualFold(strings.TrimSuffix(q.name, "."), ServiceType) && (q.qtype == typePTR || q.qtype == 255) {
				a.writeAnswer(addr, true)
				break
			}
			if strings.EqualFold(strings.TrimSuffix(q.name, "."), a.host+".local") {
				a.writeAnswer(addr, false)
				break
			}
		}
		// Learn from answers other devices send.
		a.absorb(msg, addr)
	}
}

// absorb turns another device's mDNS answer into a Device.
func (a *Advertiser) absorb(msg dnsMessage, from *net.UDPAddr) {
	var (
		id     proto.DeviceID
		name   string
		port   int
		feats  uint32
		fp     [8]byte
		ip     net.IP
		haveID bool
	)
	for _, rr := range msg.answers {
		switch rr.typ {
		case typeTXT:
			for _, kv := range rr.txt {
				k, v, _ := strings.Cut(kv, "=")
				switch k {
				case "id":
					b, err := hexDecode8(v)
					if err == nil {
						id = b
						haveID = true
					}
				case "name":
					name = v
				case "feat":
					var f uint64
					_, _ = fmt.Sscanf(v, "%d", &f)
					feats = uint32(f)
				case "fp":
					copy(fp[:], v)
				}
			}
		case typeSRV:
			port = int(rr.port)
		case typeA:
			if len(rr.data) == 4 {
				ip = net.IPv4(rr.data[0], rr.data[1], rr.data[2], rr.data[3])
			}
		}
	}
	if !haveID || port == 0 || id == a.self {
		return
	}
	if ip == nil {
		ip = from.IP
	}
	a.mu.Lock()
	cb := a.onDevice
	a.mu.Unlock()
	if cb != nil {
		cb(Device{
			ID: id, Name: name, Addr: ip.String(), Port: port,
			Features: feats, FPrefix: fp, Source: "mdns",
		}, "mdns")
	}
}

// writeAnswer replies with PTR/SRV/TXT/A for our service.
func (a *Advertiser) writeAnswer(to *net.UDPAddr, withPTR bool) {
	b := newDNSBuilder()
	if withPTR {
		b.addPTR(ServiceType, ServiceType+".")
	}
	b.addSRV(ServiceType+".", a.host+".local", uint16(a.ann.Port))
	b.addTXT(ServiceType+".", a.ann)
	if a.ip != nil {
		b.addA(a.host+".local", a.ip.To4())
	}
	_, _ = a.conn.WriteToUDP(b.bytes(), to)
}

// Announce sends an unsolicited answer so peers see us without querying.
func (a *Advertiser) Announce() error {
	b := newDNSBuilder()
	b.addPTR(ServiceType, ServiceType+".")
	b.addSRV(ServiceType+".", a.host+".local", uint16(a.ann.Port))
	b.addTXT(ServiceType+".", a.ann)
	if a.ip != nil {
		b.addA(a.host+".local", a.ip.To4())
	}
	_, err := a.conn.WriteToUDP(b.bytes(), mdnsAddr)
	return err
}

// Query asks the network for Ferry services.
func (a *Advertiser) Query() error {
	b := newDNSBuilder()
	b.addQuestion(ServiceType, typePTR)
	b.addQuestion(ServiceType+".", typeTXT)
	_, err := a.conn.WriteToUDP(b.bytes(), mdnsAddr)
	return err
}

// QueryEvery repeats the query until Stop.
func (a *Advertiser) QueryEvery(d time.Duration) {
	go func() {
		for {
			_ = a.Query()
			select {
			case <-time.After(d):
			case <-a.done:
				return
			}
		}
	}()
}

// Stop closes the socket.
func (a *Advertiser) Stop() error {
	var err error
	a.once.Do(func() {
		close(a.done)
		err = a.conn.Close()
	})
	return err
}

// ---- minimal DNS wire format ----

type dnsQuestion struct {
	name  string
	qtype uint16
}

type dnsRR struct {
	name string
	typ  uint16
	port uint16
	txt  []string
	data []byte
}

type dnsMessage struct {
	questions []dnsQuestion
	answers   []dnsRR
}

// parseDNS decodes enough of a DNS message to read questions and the four
// record types Ferry uses. Compression pointers are followed with a depth cap so
// a malicious packet cannot make the parser loop.
func parseDNS(b []byte) (dnsMessage, error) {
	var m dnsMessage
	if len(b) < 12 {
		return m, errs.ErrFrame.WithHint("dns header too short")
	}
	qd := int(binary.BigEndian.Uint16(b[4:6]))
	an := int(binary.BigEndian.Uint16(b[6:8]))
	off := 12
	for i := 0; i < qd; i++ {
		name, next, err := readName(b, off)
		if err != nil {
			return m, err
		}
		if next+4 > len(b) {
			return m, errs.ErrFrame
		}
		m.questions = append(m.questions, dnsQuestion{
			name:  name,
			qtype: binary.BigEndian.Uint16(b[next : next+2]),
		})
		off = next + 4
	}
	for i := 0; i < an; i++ {
		name, next, err := readName(b, off)
		if err != nil {
			return m, err
		}
		if next+10 > len(b) {
			return m, errs.ErrFrame
		}
		typ := binary.BigEndian.Uint16(b[next : next+2])
		rdlen := int(binary.BigEndian.Uint16(b[next+8 : next+10]))
		rdata := next + 10
		if rdata+rdlen > len(b) {
			return m, errs.ErrFrame
		}
		rr := dnsRR{name: name, typ: typ}
		switch typ {
		case typeSRV:
			if rdlen >= 6 {
				rr.port = binary.BigEndian.Uint16(b[rdata+4 : rdata+6])
			}
		case typeTXT:
			rr.txt = parseTXT(b[rdata : rdata+rdlen])
		case typeA:
			rr.data = b[rdata : rdata+rdlen]
		case typeAAAA:
			rr.data = b[rdata : rdata+rdlen]
		}
		m.answers = append(m.answers, rr)
		off = rdata + rdlen
	}
	return m, nil
}

func parseTXT(b []byte) []string {
	var out []string
	for i := 0; i < len(b); {
		n := int(b[i])
		i++
		if i+n > len(b) {
			break
		}
		if n > 0 {
			out = append(out, string(b[i:i+n]))
		}
		i += n
	}
	return out
}

// readName decodes a possibly-compressed name, returning the offset just past
// it in the original stream.
func readName(b []byte, off int) (string, int, error) {
	var parts []string
	next := off
	jumped := false
	for depth := 0; depth < 16; depth++ {
		if off >= len(b) {
			return "", 0, errs.ErrFrame
		}
		n := int(b[off])
		if n == 0 {
			off++
			if !jumped {
				next = off
			}
			return strings.Join(parts, "."), next, nil
		}
		// Top two bits set means a compression pointer.
		if n&0xc0 == 0xc0 {
			if off+1 >= len(b) {
				return "", 0, errs.ErrFrame
			}
			ptr := int(binary.BigEndian.Uint16(b[off:off+2]) & 0x3fff)
			if !jumped {
				next = off + 2
				jumped = true
			}
			if ptr >= len(b) || ptr == off {
				return "", 0, errs.ErrFrame
			}
			off = ptr
			continue
		}
		off++
		if off+n > len(b) {
			return "", 0, errs.ErrFrame
		}
		parts = append(parts, string(b[off:off+n]))
		off += n
	}
	return "", 0, errs.ErrFrame.WithHint("dns name compression too deep")
}

type dnsBuilder struct {
	buf []byte
}

func newDNSBuilder() *dnsBuilder {
	return &dnsBuilder{buf: make([]byte, 12)}
}

func (b *dnsBuilder) setCount(field int, n int) {
	binary.BigEndian.PutUint16(b.buf[field:field+2], uint16(n))
}

func (b *dnsBuilder) writeName(name string) {
	name = strings.TrimSuffix(name, ".")
	for _, label := range strings.Split(name, ".") {
		if label == "" {
			continue
		}
		if len(label) > 63 {
			label = label[:63]
		}
		b.buf = append(b.buf, byte(len(label)))
		b.buf = append(b.buf, label...)
	}
	b.buf = append(b.buf, 0)
}

func (b *dnsBuilder) addQuestion(name string, qtype uint16) {
	b.writeName(name)
	var q [4]byte
	binary.BigEndian.PutUint16(q[0:2], qtype)
	binary.BigEndian.PutUint16(q[2:4], classIN)
	b.buf = append(b.buf, q[:]...)
	qd := int(binary.BigEndian.Uint16(b.buf[4:6]))
	b.setCount(4, qd+1)
}

// add header for an answer record. Flags: response + authoritative.
func (b *dnsBuilder) beginAnswer() {
	if b.buf[2] == 0 && b.buf[3] == 0 {
		b.buf[2] = 0x84 // QR + AA
	}
}

func (b *dnsBuilder) addPTR(name, target string) {
	b.beginAnswer()
	b.writeName(name)
	// type(2) + class(2) + ttl(4); the rdata length is patched in below.
	var hdr [8]byte
	binary.BigEndian.PutUint16(hdr[0:2], typePTR)
	binary.BigEndian.PutUint16(hdr[2:4], classIN)
	binary.BigEndian.PutUint32(hdr[4:8], 120)
	b.buf = append(b.buf, hdr[:]...)
	// rdata length must be filled after writing the target.
	lenPos := len(b.buf)
	b.buf = append(b.buf, 0, 0)
	start := len(b.buf)
	b.writeName(target)
	binary.BigEndian.PutUint16(b.buf[lenPos:lenPos+2], uint16(len(b.buf)-start))
	b.bumpAn()
}

func (b *dnsBuilder) addSRV(name, target string, port uint16) {
	b.beginAnswer()
	b.writeName(name)
	var hdr [8]byte
	binary.BigEndian.PutUint16(hdr[0:2], typeSRV)
	binary.BigEndian.PutUint16(hdr[2:4], classIN|0x8000)
	binary.BigEndian.PutUint32(hdr[4:8], 120)
	b.buf = append(b.buf, hdr[:]...)
	lenPos := len(b.buf)
	b.buf = append(b.buf, 0, 0)
	start := len(b.buf)
	b.buf = append(b.buf, 0, 0, 0, 0) // priority, weight
	var p [2]byte
	binary.BigEndian.PutUint16(p[:], port)
	b.buf = append(b.buf, p[:]...)
	b.writeName(target)
	binary.BigEndian.PutUint16(b.buf[lenPos:lenPos+2], uint16(len(b.buf)-start))
	b.bumpAn()
}

func (b *dnsBuilder) addTXT(name string, ann Announcement) {
	b.beginAnswer()
	b.writeName(name)
	var hdr [8]byte
	binary.BigEndian.PutUint16(hdr[0:2], typeTXT)
	binary.BigEndian.PutUint16(hdr[2:4], classIN|0x8000)
	binary.BigEndian.PutUint32(hdr[4:8], 120)
	b.buf = append(b.buf, hdr[:]...)
	lenPos := len(b.buf)
	b.buf = append(b.buf, 0, 0)
	start := len(b.buf)
	for _, kv := range []string{
		"id=" + hex8(ann.DeviceID),
		"name=" + ann.Name,
		"v=1",
		fmt.Sprintf("feat=%d", ann.Features),
		fmt.Sprintf("port=%d", ann.Port),
		"fp=" + string(ann.FPrefix[:]),
	} {
		if len(kv) > 255 {
			kv = kv[:255]
		}
		b.buf = append(b.buf, byte(len(kv)))
		b.buf = append(b.buf, kv...)
	}
	binary.BigEndian.PutUint16(b.buf[lenPos:lenPos+2], uint16(len(b.buf)-start))
	b.bumpAn()
}

func (b *dnsBuilder) addA(name string, ip net.IP) {
	b.beginAnswer()
	b.writeName(name)
	var hdr [10]byte
	binary.BigEndian.PutUint16(hdr[0:2], typeA)
	binary.BigEndian.PutUint16(hdr[2:4], classIN|0x8000)
	binary.BigEndian.PutUint32(hdr[4:8], 120)
	binary.BigEndian.PutUint16(hdr[8:10], 4)
	b.buf = append(b.buf, hdr[:]...)
	b.buf = append(b.buf, ip...)
	b.bumpAn()
}

func (b *dnsBuilder) bumpAn() {
	an := int(binary.BigEndian.Uint16(b.buf[6:8]))
	b.setCount(6, an+1)
}

func (b *dnsBuilder) bytes() []byte { return b.buf }

// ---- helpers ----

func hex8(id proto.DeviceID) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, 16)
	for _, b := range id {
		out = append(out, digits[b>>4], digits[b&0xf])
	}
	return string(out)
}

// hexDecode8 parses exactly 16 hex characters into a device id.
func hexDecode8(s string) (proto.DeviceID, error) {
	var id proto.DeviceID
	if len(s) != 16 {
		return id, errors.New("device id must be 16 hex characters")
	}
	for i := 0; i < 8; i++ {
		hi, err := hexVal(s[i*2])
		if err != nil {
			return id, err
		}
		lo, err := hexVal(s[i*2+1])
		if err != nil {
			return id, err
		}
		id[i] = hi<<4 | lo
	}
	return id, nil
}

func hexVal(c byte) (byte, error) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', nil
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, nil
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, nil
	}
	return 0, errors.New("not a hex digit")
}

// sanitizeHost turns a display name into a DNS label.
func sanitizeHost(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	s := strings.Trim(b.String(), "-")
	if s == "" {
		s = "ferry"
	}
	if len(s) > 40 {
		s = s[:40]
	}
	return s
}

// localIPv4 returns the first non-loopback IPv4 address, preferring the private
// ranges a LAN transfer actually uses.
func localIPv4(iface string) net.IP {
	var ifaces []net.Interface
	if iface != "" && iface != "0.0.0.0" {
		if i, err := net.InterfaceByName(iface); err == nil {
			ifaces = []net.Interface{*i}
		}
	}
	if ifaces == nil {
		all, err := net.Interfaces()
		if err != nil {
			return nil
		}
		ifaces = all
	}
	var fallback net.IP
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
			v4 := ipnet.IP.To4()
			if v4 == nil || v4.IsLoopback() || v4.IsLinkLocalUnicast() {
				continue
			}
			if v4.IsPrivate() {
				return v4
			}
			if fallback == nil {
				fallback = v4
			}
		}
	}
	return fallback
}
