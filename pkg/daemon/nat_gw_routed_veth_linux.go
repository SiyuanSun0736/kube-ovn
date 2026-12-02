//go:build linux

package daemon

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/klog/v2"

	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

const (
	// routedVethNetlinkProtocol is a dedicated rtnetlink protocol identifier
	// outside standard reserved rt_protos, used to tag kernel policy rules and
	// routes managed by routed-veth so bootstrap/cleanup never touches manual rules.
	routedVethNetlinkProtocol = 198

	// Policy rule priority constants for routed-veth WAN tables (e.g. bond0.2000..2009).
	routedVethRulePriorityBase      = 10000
	routedVethRulePriorityVlanBase  = 2000
	routedVethRulePriorityRange     = 10
	routedVethLinuxMainRulePriority = 32766
)

type routedVethManagedEIP struct {
	wanTable int
	priority int
}

type routedVethWanConfig struct {
	device   string
	gateway  net.IP
	table    int
	priority int
}

var (
	routedVethMu           sync.Mutex
	managedRoutedVethEIPs  = make(map[string]routedVethManagedEIP)
	routedVethBootstrapped bool
)

func (c *Controller) reconcileNatGwRoutedVeth() {
	pods, err := c.podsLister.List(labels.SelectorFromSet(labels.Set{
		util.VpcNatGatewayLabel: "true",
	}))
	if err != nil {
		klog.Errorf("routed-veth: failed to list NAT gateway pods on node %s: %v", c.config.NodeName, err)
		return
	}

	eips, err := c.iptablesEipsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("routed-veth: failed to list iptables-eips on node %s: %v", c.config.NodeName, err)
		return
	}

	eipsByGw := make(map[string][]string)
	for _, eip := range eips {
		if eip.Spec.NatGwDp == "" || eip.Spec.V4ip == "" || !eip.Status.Ready {
			continue
		}
		eipsByGw[eip.Spec.NatGwDp] = append(eipsByGw[eip.Spec.NatGwDp], eip.Spec.V4ip)
	}

	desiredEIPs := make(map[string]routedVethManagedEIP)
	activeTables := make(map[int]bool)
	hadTransientError := false

	for _, pod := range pods {
		if pod.Spec.NodeName != c.config.NodeName || pod.Status.Phase != corev1.PodRunning || pod.DeletionTimestamp != nil {
			continue
		}
		if !util.IsNatGwRoutedVethMode(pod.Annotations) {
			continue
		}
		natGwName := pod.Labels[util.VpcNatGatewayNameLabel]
		if natGwName == "" {
			klog.Errorf("routed-veth: NAT GW pod %s/%s missing label %s", pod.Namespace, pod.Name, util.VpcNatGatewayNameLabel)
			hadTransientError = true
			continue
		}

		wanCfg, err := c.resolveRoutedVethWanConfig(pod)
		if err != nil {
			klog.Errorf("routed-veth: invalid WAN config for pod %s/%s (gw=%s): %v", pod.Namespace, pod.Name, natGwName, err)
			hadTransientError = true
			continue
		}

		gwEIPs := eipsByGw[natGwName]
		if err := c.reconcileRoutedVethPod(pod, wanCfg, gwEIPs); err != nil {
			klog.Errorf("routed-veth: failed to reconcile pod %s/%s (gw=%s): %v", pod.Namespace, pod.Name, natGwName, err)
			hadTransientError = true
			continue
		}

		activeTables[wanCfg.table] = true
		for _, eip := range gwEIPs {
			desiredEIPs[eip] = routedVethManagedEIP{
				wanTable: wanCfg.table,
				priority: wanCfg.priority,
			}
		}
	}

	if hadTransientError {
		// Skip stale EIP cleanup on transient pod reconcile errors to avoid flapping active rules/routes.
		return
	}

	c.bootstrapManagedRoutedVethEIPs()
	cleanupStaleRoutedVethEIPs(desiredEIPs, activeTables)
}

func (c *Controller) resolveRoutedVethWanConfig(pod *corev1.Pod) (*routedVethWanConfig, error) {
	node, err := c.nodesLister.Get(c.config.NodeName)
	if err != nil {
		return nil, fmt.Errorf("get node %s: %w", c.config.NodeName, err)
	}

	lookup := func(key string) string {
		if v := strings.TrimSpace(pod.Annotations[key]); v != "" {
			return v
		}
		return strings.TrimSpace(node.Annotations[key])
	}

	device := lookup(util.VpcNatGatewayWanDeviceAnnotation)
	if device == "" {
		return nil, fmt.Errorf("missing %s on pod or node", util.VpcNatGatewayWanDeviceAnnotation)
	}
	gwStr := lookup(util.VpcNatGatewayWanGatewayAnnotation)
	gwIP := net.ParseIP(gwStr).To4()
	if gwIP == nil {
		return nil, fmt.Errorf("invalid IPv4 %s=%q", util.VpcNatGatewayWanGatewayAnnotation, gwStr)
	}
	tableStr := lookup(util.VpcNatGatewayWanTableAnnotation)
	table, err := strconv.Atoi(tableStr)
	if err != nil || table <= 0 {
		return nil, fmt.Errorf("invalid %s=%q", util.VpcNatGatewayWanTableAnnotation, tableStr)
	}
	return &routedVethWanConfig{
		device:   device,
		gateway:  gwIP,
		table:    table,
		priority: routedVethRulePriority(table),
	}, nil
}

func routedVethRulePriority(table int) int {
	if table >= routedVethRulePriorityVlanBase && table < routedVethRulePriorityVlanBase+routedVethRulePriorityRange {
		return routedVethRulePriorityBase + table
	}
	if table+routedVethRulePriorityBase < routedVethLinuxMainRulePriority {
		return routedVethRulePriorityBase + table
	}
	return routedVethRulePriorityBase + routedVethRulePriorityVlanBase + (table % routedVethRulePriorityRange)
}

func inferPodEth0Provider(pod *corev1.Pod) string {
	defaultNet := strings.TrimSpace(pod.Annotations[util.DefaultNetworkAnnotation])
	if defaultNet == "" {
		return util.OvnProvider
	}
	parts := strings.Split(defaultNet, "/")
	if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
		return fmt.Sprintf("%s.%s.%s", parts[1], parts[0], util.OvnProvider)
	}
	return util.OvnProvider
}

func inspectPodNet1(podNetns string) (peerIfindex int, net1IP net.IP, err error) {
	podNS, err := ns.GetNS(podNetns)
	if err != nil {
		return 0, nil, fmt.Errorf("open netns %q: %w", podNetns, err)
	}
	defer podNS.Close()

	err = podNS.Do(func(_ ns.NetNS) error {
		link, err := netlink.LinkByName(util.NatGwExternalInterface)
		if err != nil {
			return fmt.Errorf("find %s in netns %q: %w", util.NatGwExternalInterface, podNetns, err)
		}
		veth, ok := link.(*netlink.Veth)
		if !ok {
			return fmt.Errorf("interface %s in netns %q is not a veth", util.NatGwExternalInterface, podNetns)
		}
		if veth.ParentIndex <= 0 {
			return fmt.Errorf("interface %s in netns %q has invalid peer index %d", util.NatGwExternalInterface, podNetns, veth.ParentIndex)
		}
		peerIfindex = veth.ParentIndex

		addrs, err := netlink.AddrList(link, netlink.FAMILY_V4)
		if err != nil {
			return fmt.Errorf("list IPv4 addresses on %s: %w", util.NatGwExternalInterface, err)
		}
		for _, addr := range addrs {
			if ip4 := addr.IP.To4(); ip4 != nil && !ip4.IsLoopback() {
				net1IP = ip4
				break
			}
		}
		return nil
	})
	if err != nil {
		return 0, nil, err
	}
	return peerIfindex, net1IP, nil
}

// deriveRoutedVethTransportPair deterministically derives a host-unique /30 link-local
// point-to-point pair from 169.254.192.0/18 based on the host veth ifindex.
func deriveRoutedVethTransportPair(hostIfindex int) (hostIP, podIP net.IP) {
	slot := (hostIfindex % 4095) + 1
	octet3 := byte((192 + (slot >> 6)) & 0xff)
	octet4 := byte(((slot & 0x3f) << 2) & 0xff)
	hostIP = net.IPv4(169, 254, octet3, octet4+1).To4()
	podIP = net.IPv4(169, 254, octet3, octet4+2).To4()
	return hostIP, podIP
}

func ensureRoutedVethPointToPoint(podNetns string, hostVeth *netlink.Veth, hostIP, podIP net.IP) error {
	mask := net.CIDRMask(30, 32)
	hostAddr := &netlink.Addr{IPNet: &net.IPNet{IP: hostIP, Mask: mask}}
	if err := netlink.AddrReplace(hostVeth, hostAddr); err != nil {
		return fmt.Errorf("replace host transport addr %s on %s: %w", hostAddr.String(), hostVeth.Attrs().Name, err)
	}

	podNS, err := ns.GetNS(podNetns)
	if err != nil {
		return fmt.Errorf("open netns %q: %w", podNetns, err)
	}
	defer podNS.Close()

	return podNS.Do(func(_ ns.NetNS) error {
		link, err := netlink.LinkByName(util.NatGwExternalInterface)
		if err != nil {
			return fmt.Errorf("find %s in netns %q: %w", util.NatGwExternalInterface, podNetns, err)
		}
		podAddr := &netlink.Addr{IPNet: &net.IPNet{IP: podIP, Mask: mask}}
		if err := netlink.AddrReplace(link, podAddr); err != nil {
			return fmt.Errorf("replace pod transport addr %s on %s: %w", podAddr.String(), util.NatGwExternalInterface, err)
		}
		defaultRoute := &netlink.Route{
			LinkIndex: link.Attrs().Index,
			Dst:       &net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)},
			Gw:        hostIP,
		}
		if err := netlink.RouteReplace(defaultRoute); err != nil {
			return fmt.Errorf("replace pod default route via %s dev %s: %w", hostIP.String(), util.NatGwExternalInterface, err)
		}
		return nil
	})
}

func (c *Controller) reconcileRoutedVethPod(pod *corev1.Pod, wanCfg *routedVethWanConfig, eips []string) error {
	eth0Provider := inferPodEth0Provider(pod)
	portName := ovs.PodNameToPortName(pod.Name, pod.Namespace, eth0Provider)
	podNetns, err := ovs.GetInterfacePodNs(portName)
	if err != nil {
		return fmt.Errorf("get pod netns for %s: %w", portName, err)
	}
	if podNetns == "" {
		return fmt.Errorf("empty pod netns for %s", portName)
	}

	peerIfindex, net1IP, err := inspectPodNet1(podNetns)
	if err != nil {
		return err
	}

	hostLink, err := netlink.LinkByIndex(peerIfindex)
	if err != nil {
		return fmt.Errorf("lookup host peer ifindex %d: %w", peerIfindex, err)
	}
	hostVeth, ok := hostLink.(*netlink.Veth)
	if !ok {
		return fmt.Errorf("host peer %s (ifindex %d) is not a veth", hostLink.Attrs().Name, peerIfindex)
	}
	if hostVeth.Attrs().MasterIndex != 0 {
		return fmt.Errorf("host peer %s is attached to master index %d, expected unbridged routed-veth", hostVeth.Attrs().Name, hostVeth.Attrs().MasterIndex)
	}

	hostIP, derivedPodIP := deriveRoutedVethTransportPair(hostVeth.Index)
	if net1IP == nil || net1IP.Equal(derivedPodIP) {
		if err := ensureRoutedVethPointToPoint(podNetns, hostVeth, hostIP, derivedPodIP); err != nil {
			return err
		}
		net1IP = derivedPodIP
	}

	wanLink, err := netlink.LinkByName(wanCfg.device)
	if err != nil {
		return fmt.Errorf("lookup WAN device %s: %w", wanCfg.device, err)
	}

	if err := ensureRoutedVethSysctls(hostVeth.Attrs().Name, wanCfg.device); err != nil {
		return err
	}

	if err := ensureRoutedVethTableRoutes(hostVeth.Index, net1IP, wanLink.Attrs().Index, wanCfg); err != nil {
		return err
	}

	for _, eipStr := range eips {
		eip := net.ParseIP(eipStr).To4()
		if eip == nil {
			klog.Errorf("routed-veth: invalid IPv4 EIP %q for pod %s/%s", eipStr, pod.Namespace, pod.Name)
			continue
		}
		if err := ensureRoutedVethEIPRouting(eip, net1IP, hostVeth.Index, wanCfg); err != nil {
			return err
		}
		routedVethMu.Lock()
		managedRoutedVethEIPs[eipStr] = routedVethManagedEIP{
			wanTable: wanCfg.table,
			priority: wanCfg.priority,
		}
		routedVethMu.Unlock()
	}

	// Write ifalias last: speaker treats its presence as the readiness signal that
	// host return routes and WAN policy routing are already in place.
	desiredAlias := util.GenNatGwHostVethAlias(string(pod.UID), util.NatGwExternalInterface)
	if desiredAlias != "" && hostVeth.Attrs().Alias != desiredAlias {
		if err := netlink.LinkSetAlias(hostVeth, desiredAlias); err != nil {
			return fmt.Errorf("set alias %q on %s: %w", desiredAlias, hostVeth.Attrs().Name, err)
		}
		klog.Infof("routed-veth: set ifalias %q on host peer %s for pod %s/%s", desiredAlias, hostVeth.Attrs().Name, pod.Namespace, pod.Name)
	}
	return nil
}

func ensureRoutedVethSysctls(hostVethName, wanDevice string) error {
	ipForwardPath := "/proc/sys/net/ipv4/ip_forward"
	if cur, err := os.ReadFile(ipForwardPath); err != nil {
		klog.Warningf("routed-veth: failed to read %s: %v", ipForwardPath, err)
	} else if strings.TrimSpace(string(cur)) != "1" {
		if err := writeSysctl(ipForwardPath, "1"); err != nil {
			return fmt.Errorf("enable ip_forward: %w", err)
		}
	}
	for _, dev := range []string{hostVethName, wanDevice} {
		path := filepath.Join("/proc/sys/net/ipv4/conf", dev, "rp_filter")
		cur, err := os.ReadFile(path) // #nosec G304 - dev is a validated netlink device name
		if err != nil {
			klog.Warningf("routed-veth: failed to read %s: %v", path, err)
			continue
		}
		if strings.TrimSpace(string(cur)) == "1" {
			if err := writeSysctl(path, "2"); err != nil {
				klog.Warningf("routed-veth: cannot set %s from 1 to 2 (read-only /proc/sys?): %v", path, err)
			}
		}
	}
	return nil
}

func writeSysctl(path, value string) error {
	return os.WriteFile(path, []byte(value), 0o600)
}

func ensureRoutedVethTableRoutes(hostIfindex int, net1IP net.IP, wanIfindex int, wanCfg *routedVethWanConfig) error {
	net1Dst := &net.IPNet{IP: net1IP, Mask: net.CIDRMask(32, 32)}
	linkRoute := &netlink.Route{
		LinkIndex: hostIfindex,
		Dst:       net1Dst,
		Scope:     netlink.SCOPE_LINK,
		Table:     wanCfg.table,
		Protocol:  netlink.RouteProtocol(routedVethNetlinkProtocol),
	}
	if err := netlink.RouteReplace(linkRoute); err != nil {
		return fmt.Errorf("replace link route %s in table %d: %w", net1Dst.String(), wanCfg.table, err)
	}

	defaultDst := &net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)}
	defaultRoute := &netlink.Route{
		LinkIndex: wanIfindex,
		Dst:       defaultDst,
		Gw:        wanCfg.gateway,
		Table:     wanCfg.table,
		Flags:     int(netlink.FLAG_ONLINK),
		Protocol:  netlink.RouteProtocol(routedVethNetlinkProtocol),
	}
	if err := netlink.RouteReplace(defaultRoute); err != nil {
		return fmt.Errorf("replace default route via %s dev %s in table %d: %w", wanCfg.gateway.String(), wanCfg.device, wanCfg.table, err)
	}
	return nil
}

func newRoutedVethEIPRule(eipDst *net.IPNet, wanTable, priority int) *netlink.Rule {
	rule := netlink.NewRule()
	rule.Family = netlink.FAMILY_V4
	rule.Src = eipDst
	rule.Table = wanTable
	rule.Priority = priority
	rule.Protocol = routedVethNetlinkProtocol
	return rule
}

func isNetlinkNotExist(err error) bool {
	return os.IsNotExist(err) || errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ESRCH)
}

func ensureRoutedVethEIPRouting(eip, net1IP net.IP, hostIfindex int, wanCfg *routedVethWanConfig) error {
	eipDst := &net.IPNet{IP: eip, Mask: net.CIDRMask(32, 32)}
	for _, table := range []int{0, wanCfg.table} {
		route := &netlink.Route{
			LinkIndex: hostIfindex,
			Dst:       eipDst,
			Gw:        net1IP,
			Table:     table,
			Protocol:  netlink.RouteProtocol(routedVethNetlinkProtocol),
		}
		if err := netlink.RouteReplace(route); err != nil {
			return fmt.Errorf("replace EIP route %s via %s in table %d: %w", eipDst.String(), net1IP.String(), table, err)
		}
	}

	rule := newRoutedVethEIPRule(eipDst, wanCfg.table, wanCfg.priority)

	existing, err := netlink.RuleList(netlink.FAMILY_V4)
	if err != nil {
		return fmt.Errorf("list IPv4 policy rules: %w", err)
	}
	for _, r := range existing {
		if r.Protocol == routedVethNetlinkProtocol && r.Src != nil && r.Src.String() == eipDst.String() && r.Table == wanCfg.table && r.Priority == wanCfg.priority {
			return nil
		}
	}
	if err := netlink.RuleAdd(rule); err != nil {
		return fmt.Errorf("add policy rule from %s lookup %d pref %d proto %d: %w", eipDst.String(), wanCfg.table, wanCfg.priority, routedVethNetlinkProtocol, err)
	}
	return nil
}

func cleanupStaleRoutedVethEIPs(desiredEIPs map[string]routedVethManagedEIP, activeTables map[int]bool) {
	routedVethMu.Lock()
	defer routedVethMu.Unlock()

	for eipStr, info := range managedRoutedVethEIPs {
		if desired, ok := desiredEIPs[eipStr]; ok && desired == info {
			continue
		}
		eip := net.ParseIP(eipStr).To4()
		if eip == nil {
			delete(managedRoutedVethEIPs, eipStr)
			continue
		}
		eipDst := &net.IPNet{IP: eip, Mask: net.CIDRMask(32, 32)}

		rule := newRoutedVethEIPRule(eipDst, info.wanTable, info.priority)
		if err := netlink.RuleDel(rule); err != nil && !isNetlinkNotExist(err) {
			klog.Errorf("routed-veth: failed to delete rule from %s lookup %d pref %d proto %d: %v", eipDst.String(), info.wanTable, info.priority, routedVethNetlinkProtocol, err)
		}

		for _, table := range []int{0, info.wanTable} {
			route := &netlink.Route{
				Dst:      eipDst,
				Table:    table,
				Protocol: netlink.RouteProtocol(routedVethNetlinkProtocol),
			}
			if err := netlink.RouteDel(route); err != nil && !isNetlinkNotExist(err) {
				klog.Errorf("routed-veth: failed to delete EIP route %s in table %d proto %d: %v", eipDst.String(), table, routedVethNetlinkProtocol, err)
			}
		}

		delete(managedRoutedVethEIPs, eipStr)
		if !activeTables[info.wanTable] {
			cleanupUnusedWanTable(info.wanTable)
		}
	}
}

func cleanupUnusedWanTable(wanTable int) {
	filter := &netlink.Route{
		Table:    wanTable,
		Protocol: netlink.RouteProtocol(routedVethNetlinkProtocol),
	}
	routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, filter, netlink.RT_FILTER_TABLE|netlink.RT_FILTER_PROTOCOL)
	if err != nil {
		klog.V(4).Infof("routed-veth: list routes in unused table %d proto %d: %v", wanTable, routedVethNetlinkProtocol, err)
		return
	}
	for i := range routes {
		rt := routes[i]
		if err := netlink.RouteDel(&rt); err != nil && !isNetlinkNotExist(err) {
			klog.V(4).Infof("routed-veth: cleanup route %v in table %d proto %d: %v", rt.Dst, wanTable, routedVethNetlinkProtocol, err)
		}
	}
}

func extractManagedRoutedVethEIPs(rules []netlink.Rule) map[string]routedVethManagedEIP {
	claimed := make(map[string]routedVethManagedEIP)
	for _, r := range rules {
		if r.Protocol != routedVethNetlinkProtocol || r.Table <= 0 {
			continue
		}
		if r.Src == nil || r.Src.IP.To4() == nil {
			continue
		}
		ones, bits := r.Src.Mask.Size()
		if ones != 32 || bits != 32 {
			continue
		}
		eipStr := r.Src.IP.To4().String()
		if _, exists := claimed[eipStr]; !exists {
			claimed[eipStr] = routedVethManagedEIP{
				wanTable: r.Table,
				priority: r.Priority,
			}
		}
	}
	return claimed
}

// bootstrapManagedRoutedVethEIPs seeds managedRoutedVethEIPs from existing kernel
// policy rules tagged with routedVethNetlinkProtocol on daemon startup so stale
// EIP rules/routes left before a restart are cleaned up without touching manual rules.
func (c *Controller) bootstrapManagedRoutedVethEIPs() {
	routedVethMu.Lock()
	if routedVethBootstrapped {
		routedVethMu.Unlock()
		return
	}
	routedVethMu.Unlock()

	rules, err := netlink.RuleList(netlink.FAMILY_V4)
	if err != nil {
		klog.Errorf("routed-veth: failed to list IPv4 policy rules during bootstrap on node %s: %v", c.config.NodeName, err)
		return
	}

	claimed := extractManagedRoutedVethEIPs(rules)

	routedVethMu.Lock()
	defer routedVethMu.Unlock()
	routedVethBootstrapped = true
	for eipStr, info := range claimed {
		if _, exists := managedRoutedVethEIPs[eipStr]; !exists {
			managedRoutedVethEIPs[eipStr] = info
		}
	}
}
