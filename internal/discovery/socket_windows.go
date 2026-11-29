//go:build windows

package discovery

import "net"

// listenBroadcast on Windows relies on the default socket options: Go already
// enables SO_BROADCAST for UDP, and SO_REUSEADDR has different semantics that
// would let a second process steal the port.
func listenBroadcast(port int) (*net.UDPConn, error) {
	pc, err := net.ListenPacket("udp4", ":"+itoa(port))
	if err != nil {
		return nil, err
	}
	return pc.(*net.UDPConn), nil
}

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
