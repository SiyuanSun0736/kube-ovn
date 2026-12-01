package netconf

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
)

// RoutedVeth reserves one /30 or an ordinal-indexed transport pool for one StatefulSet.
type RoutedVeth struct {
	CIDR     string `json:"cidr,omitempty"`
	PoolCIDR string `json:"poolCIDR,omitempty"`
	MTU      int    `json:"mtu,omitempty"`
}

func (c *NetConf) RoutedPrefix() (netip.Prefix, error) {
	cfg := c.RoutedVeth
	if c.Type != "kube-ovn" || cfg == nil || c.IPAM != nil || c.DisableIPAM || len(c.Routes) != 0 {
		return netip.Prefix{}, fmt.Errorf("network %s: routedVeth requires standalone kube-ovn CNI and owns its addresses and routes", c.Name)
	}
	cidr := cfg.CIDR
	if cfg.PoolCIDR != "" {
		if cidr != "" {
			return netip.Prefix{}, fmt.Errorf("network %s: choose either cidr or poolCIDR", c.Name)
		}
		cidr = cfg.PoolCIDR
	}
	prefix, err := netip.ParsePrefix(cidr)
	if err != nil || !prefix.Addr().Is4() || prefix.Bits() > 30 || (cfg.PoolCIDR == "" && prefix.Bits() != 30) || prefix.Masked() != prefix {
		return netip.Prefix{}, fmt.Errorf("network %s: invalid IPv4 transport network %q", c.Name, cidr)
	}
	if cfg.MTU != 0 && (cfg.MTU < 68 || cfg.MTU > 65535) {
		return netip.Prefix{}, fmt.Errorf("network %s: invalid transport MTU %d", c.Name, cfg.MTU)
	}
	return prefix, nil
}

// RoutedPodPrefix assigns the StatefulSet ordinal a stable /30 on every node.
func (c *NetConf) RoutedPodPrefix(podName string) (netip.Prefix, error) {
	pool, err := c.RoutedPrefix()
	if err != nil || c.RoutedVeth.PoolCIDR == "" {
		return pool, err
	}
	i := strings.LastIndexByte(podName, '-')
	if i <= 0 {
		return netip.Prefix{}, fmt.Errorf("network %s: missing StatefulSet ordinal in pod %q", c.Name, podName)
	}
	ordinal, err := strconv.ParseUint(podName[i+1:], 10, 32)
	if err != nil || strconv.FormatUint(ordinal, 10) != podName[i+1:] || ordinal >= uint64(1)<<(30-pool.Bits()) {
		return netip.Prefix{}, fmt.Errorf("network %s: pod %q has invalid ordinal for pool %s", c.Name, podName, pool)
	}
	base := pool.Addr().As4()
	binary.BigEndian.PutUint32(base[:], binary.BigEndian.Uint32(base[:])+uint32(ordinal*4)) // #nosec G115 -- ordinal is bounded by the pool size.
	return netip.PrefixFrom(netip.AddrFrom4(base), 30), nil
}
