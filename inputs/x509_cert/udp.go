package x509_cert

import "net"

// connectedUDPConn adapts a connected UDP socket to the PacketConn API used by
// DTLS. Keeping the socket connected preserves peer filtering, ICMP errors, and
// address-family selection. All reads and writes use the fixed dialed peer.
type connectedUDPConn struct {
	*net.UDPConn
}

func (c connectedUDPConn) ReadFrom(b []byte) (int, net.Addr, error) {
	n, err := c.Read(b)
	return n, c.RemoteAddr(), err
}

func (c connectedUDPConn) WriteTo(b []byte, _ net.Addr) (int, error) {
	return c.Write(b)
}
