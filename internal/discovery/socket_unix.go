//go:build darwin || linux

package discovery

import (
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

// listenBroadcast binds the probe port with SO_REUSEADDR so several Ferry
// instances on one machine can share it, and SO_BROADCAST so probes leave the
// host.
func listenBroadcast(port int) (*net.UDPConn, error) {
	lc := net.ListenConfig{
		Control: func(network, address string, c syscall.RawConn) error {
			var setErr error
			err := c.Control(func(fd uintptr) {
				if e := unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEADDR, 1); e != nil {
					setErr = e
					return
				}
				if e := unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_BROADCAST, 1); e != nil {
					setErr = e
					return
				}
				// BSD/macOS needs SO_REUSEPORT to share a bound UDP port.
				_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, 0x0200 /* SO_REUSEPORT */, 1)
			})
			if err != nil {
				return err
			}
			return setErr
		},
	}
	pc, err := lc.ListenPacket(nil, "udp4", ":"+itoa(port))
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
