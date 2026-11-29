package relay

import (
	"context"

	"github.com/quic-go/quic-go"
)

// quicListenerAlias hides the quic type from the test file.
type quicListenerAlias = quic.Listener

// quicDial opens a plain QUIC connection to the relay with no verification, which
// is correct here: the relay is authenticated by the token, and the payload by
// the peers' own keys.
func quicDial(ctx context.Context, addr string) (*quic.Conn, error) {
	cfg := relayTLS()
	// The client side must not present a certificate and must not require one.
	cfg.Certificates = nil
	cfg.InsecureSkipVerify = true
	cfg.ServerName = "ferry-relay"
	return quic.DialAddr(ctx, addr, cfg, quicConfig())
}
