package speaker

import (
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	core "k8s.io/api/core/v1"

	"github.com/kubeovn/kube-ovn/pkg/util"
)

const haARPFilterPriority = 5

func haARPFilter(index int) netlink.Filter {
	return &netlink.Flower{
		FilterAttrs: netlink.FilterAttrs{
			LinkIndex: index, Parent: netlink.HANDLE_MIN_INGRESS,
			Priority: haARPFilterPriority, Handle: 1, Protocol: unix.ETH_P_ARP,
		},
		// This filter attaches only to a software veth. Leave flower flags at zero.
		Actions: []netlink.Action{&netlink.GenericAction{ActionAttrs: netlink.ActionAttrs{
			Action: netlink.TC_ACT_SHOT,
		}}},
	}
}

func (c *Controller) reconcileHARPGuard(p *core.Pod, index int, enabled bool) error {
	link, err := netlink.LinkByIndex(index)
	if err != nil {
		return err
	}
	if _, ok := link.(*netlink.Veth); !ok {
		return fmt.Errorf("interface %s (%d) for Pod %s/%s is not a veth", link.Attrs().Name, index, p.Namespace, p.Name)
	}
	filter := haARPFilter(index)
	if !enabled {
		if err := netlink.FilterDel(filter); err != nil && !errors.Is(err, unix.ENOENT) && !errors.Is(err, unix.EINVAL) {
			return fmt.Errorf("remove ARP guard on veth %s (%d): %w", link.Attrs().Name, index, err)
		}
		return c.patchHAPodAck(p, util.NatGatewayHAARPGuard, "")
	}
	qdisc := &netlink.Clsact{QdiscAttrs: netlink.QdiscAttrs{
		LinkIndex: index, Handle: netlink.MakeHandle(0xffff, 0), Parent: netlink.HANDLE_CLSACT,
	}}
	if err := netlink.QdiscAdd(qdisc); err != nil && !errors.Is(err, unix.EEXIST) {
		return fmt.Errorf("add clsact on veth %s (%d): %w", link.Attrs().Name, index, err)
	}
	// Replace only our own ARP rule. IPv4 and all other protocols follow the usual OVS path.
	if err := netlink.FilterReplace(filter); err != nil {
		return fmt.Errorf("install ARP guard on veth %s (%d): %w", link.Attrs().Name, index, err)
	}
	now := time.Now()
	if util.NatGatewayGuardIndex(p, now.Add(20*time.Second)) != index {
		return c.patchHAPodAck(p, util.NatGatewayHAARPGuard, fmt.Sprintf("%s|%d|%d", util.NatGatewayInstance(p), index, now.Unix()))
	}
	return nil
}

// An explicit kernel proxy entry for the shared VIP must never coexist with a
// routed HA member. Leave neighbour settings for other addresses alone.
func checkHAProxyARP(ip net.IP) error {
	entries, err := netlink.NeighProxyList(0, unix.AF_INET)
	if err != nil {
		return fmt.Errorf("list IPv4 proxy neighbours for HA EIP %s: %w", ip, err)
	}
	for _, e := range entries {
		if ip.Equal(e.IP) {
			return fmt.Errorf("HA EIP %s is configured as a proxy neighbour on ifindex %d", ip, e.LinkIndex)
		}
	}
	return nil
}
