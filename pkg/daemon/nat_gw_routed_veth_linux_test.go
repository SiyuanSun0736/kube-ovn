//go:build linux

package daemon

import (
	"net"
	"testing"
)

func TestDeriveRoutedVethTransportPair(t *testing.T) {
	_, reservedNet, err := net.ParseCIDR("169.254.192.0/18")
	if err != nil {
		t.Fatalf("parse CIDR: %v", err)
	}

	seen := make(map[string]int)
	for _, ifindex := range []int{1, 2, 17, 100, 4094, 4095} {
		hostIP, podIP := deriveRoutedVethTransportPair(ifindex)
		if hostIP == nil || podIP == nil {
			t.Fatalf("ifindex=%d: expected non-nil IPs", ifindex)
		}
		if !reservedNet.Contains(hostIP) || !reservedNet.Contains(podIP) {
			t.Fatalf("ifindex=%d: IPs %s / %s outside %s", ifindex, hostIP, podIP, reservedNet)
		}
		if hostIP.Equal(podIP) {
			t.Fatalf("ifindex=%d: hostIP equals podIP (%s)", ifindex, hostIP)
		}
		if prev, ok := seen[podIP.String()]; ok {
			t.Fatalf("ifindex=%d collides with ifindex=%d on podIP %s", ifindex, prev, podIP)
		}
		seen[podIP.String()] = ifindex

		// Verify determinism and /30 subnet alignment.
		hostIP2, podIP2 := deriveRoutedVethTransportPair(ifindex)
		if !hostIP.Equal(hostIP2) || !podIP.Equal(podIP2) {
			t.Fatalf("ifindex=%d: non-deterministic derivation", ifindex)
		}
		mask := net.CIDRMask(30, 32)
		if !hostIP.Mask(mask).Equal(podIP.Mask(mask)) {
			t.Fatalf("ifindex=%d: %s and %s not in same /30", ifindex, hostIP, podIP)
		}
	}
}
