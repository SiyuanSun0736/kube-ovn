package daemon

import (
	"encoding/json"
	"fmt"
	"net"
	"net/netip"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	"k8s.io/klog/v2"
)

// Administrators provision each WAN table's gateway and connected routes in the
// host network configuration. The daemon owns only selectors for local routed VIPs.
const routedWANAnnotation = "ovn.kubernetes.io/routed-wan-tables"

type routedWAN struct {
	Prefix   netip.Prefix `json:"prefix"`
	Table    int          `json:"table"`
	Priority int          `json:"priority"`
}

func parseRoutedWAN(raw string) ([]routedWAN, error) {
	if raw == "" {
		return nil, nil
	}
	var entries []routedWAN
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil, err
	}
	seen := map[netip.Prefix]bool{}
	for _, w := range entries {
		if !w.Prefix.Addr().Is4() || w.Prefix != w.Prefix.Masked() || seen[w.Prefix] || w.Table < 1 || (w.Table >= 252 && w.Table <= 255) || w.Table > 2147483647 || w.Priority < 2 || w.Priority >= 32766 {
			return nil, fmt.Errorf("invalid or duplicate routed WAN prefix %s, table %d priority %d", w.Prefix, w.Table, w.Priority)
		}
		seen[w.Prefix] = true
	}
	return entries, nil
}

type vipWANRule struct {
	vip             netip.Addr
	iif             string
	table, priority int
}

func wantedWANRules(entries []routedWAN, vip netip.Addr, iif string) []vipWANRule {
	var best *routedWAN
	for i := range entries {
		w := &entries[i]
		if w.Prefix.Contains(vip) && (best == nil || best.Prefix.Bits() < w.Prefix.Bits()) {
			best = w
		}
	}
	if best == nil {
		return nil
	}
	return []vipWANRule{{vip, "", unix.RT_TABLE_MAIN, best.Priority - 1}, {vip, iif, best.Table, best.Priority}}
}

func (k vipWANRule) rule() *netlink.Rule {
	r := netlink.NewRule()
	r.Family = netlink.FAMILY_V4
	r.Protocol = routedEIPProtocol
	r.Priority = k.priority
	r.Table = k.table
	prefix := &net.IPNet{IP: k.vip.AsSlice(), Mask: net.CIDRMask(32, 32)}
	if k.iif == "" {
		r.Dst = prefix
	} else {
		r.Src = prefix
		r.IifName = k.iif
	}
	return r
}

func ownedWANRule(r netlink.Rule) (vipWANRule, bool) {
	if r.Protocol != routedEIPProtocol {
		return vipWANRule{}, false
	}
	var addr *net.IPNet
	switch {
	case r.Table == unix.RT_TABLE_MAIN && r.IifName == "" && r.Src == nil:
		addr = r.Dst
	case r.IifName != "" && r.Dst == nil:
		addr = r.Src
	}
	if addr == nil {
		return vipWANRule{}, false
	}
	ones, bits := addr.Mask.Size()
	if ones != 32 || bits != 32 {
		return vipWANRule{}, false
	}
	vip, ok := netip.AddrFromSlice(addr.IP.To4())
	return vipWANRule{vip, r.IifName, r.Table, r.Priority}, ok
}

func syncWANRules(node string, desired map[vipWANRule]bool) {
	existing, err := netlink.RuleList(netlink.FAMILY_V4)
	if err != nil {
		klog.Errorf("list routed WAN rules on %s: %v", node, err)
		return
	}
	var stale []netlink.Rule
	for _, r := range existing {
		key, ok := ownedWANRule(r)
		if !ok {
			continue
		}
		if !desired[key] {
			stale = append(stale, r)
		} else {
			delete(desired, key)
		}
	}
	// Install replacements first so a failed allocation keeps the old path.
	for k := range desired {
		if err := netlink.RuleAdd(k.rule()); err != nil {
			klog.Errorf("add routed WAN rule on %s VIP %s iif %q table %d priority %d: %v", node, k.vip, k.iif, k.table, k.priority, err)
			return
		}
	}
	for _, r := range stale {
		if err := netlink.RuleDel(&r); err != nil {
			klog.Errorf("delete routed WAN rule on %s %s iif %q: %v", node, r.String(), r.IifName, err)
		}
	}
}
