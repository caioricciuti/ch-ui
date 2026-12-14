package pipelines

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"syscall"
	"time"
)

var errSourceAddress = errors.New("the source resolves to an address pipelines may not reach (link-local, metadata or multicast)")

// sourceDialControl runs on the resolved address of every connection a source
// opens. Private and loopback servers are ordinary sources; link-local,
// cloud metadata, unspecified and multicast addresses never are.
func sourceDialControl(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return errSourceAddress
	}
	ip := ap.Addr().Unmap()
	if ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() ||
		ip == netip.MustParseAddr("fd00:ec2::254") || ip == netip.MustParseAddr("100.100.100.200") {
		return errSourceAddress
	}
	return nil
}

// sourceDialer dials for the source connectors. It has the methods the
// PostgreSQL, MySQL, Kafka and S3 clients ask for.
type sourceDialer struct{ timeout time.Duration }

func (d sourceDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, errors.New("sources connect over TCP only")
	}
	nd := net.Dialer{Timeout: d.timeout, KeepAlive: 30 * time.Second, Control: sourceDialControl}
	return nd.DialContext(ctx, network, address)
}

func (d sourceDialer) Dial(network, address string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, address)
}

func (d sourceDialer) DialTimeout(network, address string, timeout time.Duration) (net.Conn, error) {
	return sourceDialer{timeout: timeout}.Dial(network, address)
}
