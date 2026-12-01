package daemon

import (
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	"k8s.io/klog/v2"

	"github.com/kubeovn/kube-ovn/pkg/util"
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
		explicitMain := len(entries) == 1 && w.Prefix.Bits() == 0 && w.Table == unix.RT_TABLE_MAIN
		if !w.Prefix.Addr().Is4() || w.Prefix != w.Prefix.Masked() || seen[w.Prefix] || w.Table < 1 || (w.Table >= 252 && w.Table <= 255 && !explicitMain) || w.Table > 2147483647 || w.Priority < 2 || w.Priority >= 32766 {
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

// Return only VIPs for which all desired selectors were actually observed.
// A write error for one VIP must neither renew its lease nor suppress other VIPs.
func syncWANRules(node string, desired map[vipWANRule]bool) map[netip.Addr]bool {
	return reconcileWANRules(node, desired, netlink.RuleList, netlink.RuleAdd, netlink.RuleDel)
}

func reconcileWANRules(node string, desired map[vipWANRule]bool, list func(int) ([]netlink.Rule, error), add, del func(*netlink.Rule) error) map[netip.Addr]bool {
	existing, err := list(netlink.FAMILY_V4)
	if err != nil {
		klog.Errorf("list routed WAN rules on %s: %v", node, err)
		return nil
	}
	present := make(map[vipWANRule]bool)
	var stale []netlink.Rule
	for _, r := range existing {
		k, ok := ownedWANRule(r)
		if !ok {
			continue
		}
		present[k] = true
		if !desired[k] {
			stale = append(stale, r)
		}
	}
	failed := make(map[netip.Addr]bool)
	for k := range desired {
		if !present[k] {
			if err := add(k.rule()); err != nil {
				klog.Errorf("add WAN rule on %s VIP %s iif %q table %d priority %d: %v", node, k.vip, k.iif, k.table, k.priority, err)
				failed[k.vip] = true
			}
		}
	}
	for _, r := range stale {
		k, _ := ownedWANRule(r)
		if failed[k.vip] {
			continue
		}
		if err := del(&r); err != nil {
			klog.Errorf("delete WAN rule on %s VIP %s iif %q table %d priority %d: %v", node, k.vip, k.iif, k.table, k.priority, err)
			failed[k.vip] = true
		}
	}
	if len(desired) == 0 {
		return nil
	}
	existing, err = list(netlink.FAMILY_V4)
	if err != nil {
		klog.Errorf("read back WAN selectors on %s: %v", node, err)
		return nil
	}
	clear(present)
	for _, r := range existing {
		if k, ok := ownedWANRule(r); ok {
			present[k] = true
			if !desired[k] {
				failed[k.vip] = true
			}
		}
	}
	verified := make(map[netip.Addr]bool)
	for k := range desired {
		if !present[k] {
			failed[k.vip] = true
		}
		verified[k.vip] = true
	}
	for vip := range failed {
		delete(verified, vip)
	}
	return verified
}

func checkRoutedWANGateway(node string, table int) bool {
	routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: table}, netlink.RT_FILTER_TABLE)
	if err != nil {
		klog.Errorf("read WAN table %d on %s: %v", table, node, err)
		return false
	}
	r := preferredWANDefault(routes)
	if r == nil {
		return false
	}
	link, err := netlink.LinkByIndex(r.LinkIndex)
	if err != nil {
		klog.Errorf("read link %d for WAN table %d gateway %s on %s: %v", r.LinkIndex, table, r.Gw, node, err)
		return false
	}
	if link.Attrs().Flags&net.FlagUp == 0 {
		return false
	}
	_, _, err = util.ArpResolve(link.Attrs().Name, r.Gw.String(), 300*time.Millisecond, 3, nil)
	if err != nil {
		klog.Errorf("probe WAN table %d dev %s gateway %s on %s: %v", table, link.Attrs().Name, r.Gw, node, err)
		return false
	}
	return true
}

// Each WAN has one designated next hop. A working backup route must not
// certify a broken preferred route, or one path of an ambiguous ECMP default.
func preferredWANDefault(routes []netlink.Route) *netlink.Route {
	var best *netlink.Route
	var tied bool
	for i := range routes {
		r := &routes[i]
		if r.Dst != nil && r.Dst.String() != "0.0.0.0/0" {
			continue
		}
		switch {
		case best == nil || r.Priority < best.Priority:
			best = r
			tied = false
		case r.Priority == best.Priority:
			tied = true
		}
	}
	if best == nil || tied || best.Type != unix.RTN_UNICAST || best.Gw.To4() == nil || best.LinkIndex == 0 || len(best.MultiPath) != 0 {
		return nil
	}
	return best
}
