package netconf

import (
	"fmt"
	"net/netip"
)

// RoutedVeth reserves a point-to-point subnet for one gateway attachment per node.
type RoutedVeth struct {
	CIDR string `json:"cidr"`
	MTU  int    `json:"mtu,omitempty"`
}

func (c *NetConf) RoutedPrefix() (netip.Prefix, error) {
	cfg := c.RoutedVeth
	if c.Type != "kube-ovn" || cfg == nil || c.IPAM != nil || c.DisableIPAM || len(c.Routes) != 0 {
		return netip.Prefix{}, fmt.Errorf("network %s: routedVeth requires standalone kube-ovn CNI and owns its addresses and routes", c.Name)
	}
	prefix, err := netip.ParsePrefix(cfg.CIDR)
	if err != nil || !prefix.Addr().Is4() || prefix.Bits() != 30 || prefix.Masked() != prefix {
		return netip.Prefix{}, fmt.Errorf("network %s: invalid IPv4 /30 transport network %q", c.Name, cfg.CIDR)
	}
	if cfg.MTU != 0 && (cfg.MTU < 68 || cfg.MTU > 65535) {
		return netip.Prefix{}, fmt.Errorf("network %s: invalid transport MTU %d", c.Name, cfg.MTU)
	}
	return prefix, nil
}
