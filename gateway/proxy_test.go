package gateway

import (
	"net"
	"net/netip"
	"testing"
)

func TestOwnAddresses(t *testing.T) {
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	behindNAT := netip.MustParseAddr("203.0.114.7")
	own := []netip.Addr{behindNAT}
	for _, address := range addresses {
		own = append(own, netip.MustParsePrefix(address.String()).Addr())
	}
	for _, ip := range own {
		if !isOwn(ip, []netip.Addr{behindNAT}) {
			t.Errorf("%s leads to this machine", ip)
		}
	}
	if other := netip.MustParseAddr("1.1.1.1"); isOwn(other, []netip.Addr{behindNAT}) {
		t.Errorf("%s is somebody else's", other)
	}
}
