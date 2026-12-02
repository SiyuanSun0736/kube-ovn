//go:build linux

package daemon

import (
	"errors"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/containernetworking/plugins/pkg/testutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	listerv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	kubeovnlister "github.com/kubeovn/kube-ovn/pkg/client/listers/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func resetRoutedVethState(t *testing.T) {
	t.Helper()
	routedVethMu.Lock()
	managedRoutedVethEIPs = make(map[string]routedVethManagedEIP)
	routedVethBootstrapped = false
	routedVethMu.Unlock()
	t.Cleanup(func() {
		routedVethMu.Lock()
		managedRoutedVethEIPs = make(map[string]routedVethManagedEIP)
		routedVethBootstrapped = false
		routedVethMu.Unlock()
	})
}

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

func TestRoutedVethRulePriority(t *testing.T) {
	cases := []struct {
		table int
		want  int
	}{
		{table: 2000, want: 12000},
		{table: 2001, want: 12001},
		{table: 2002, want: 12002},
		{table: 100, want: 10100},
		{table: 50000, want: 12000},
		{table: 50003, want: 12003},
	}
	for _, tc := range cases {
		if got := routedVethRulePriority(tc.table); got != tc.want {
			t.Fatalf("routedVethRulePriority(%d) = %d, want %d", tc.table, got, tc.want)
		}
	}
}

func TestResolveSubnetRoutedVethWanConfig(t *testing.T) {
	t.Run("macvlan vlan subinterface derives device, gateway and table", func(t *testing.T) {
		subnet := &kubeovnv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{
				Name: "ext-vlan2000",
				Annotations: map[string]string{
					util.NadMacvlanMasterAnnotation: "bond0.2000",
				},
			},
			Spec: kubeovnv1.SubnetSpec{
				Gateway: "117.149.249.1",
			},
		}
		cfg, managed, err := resolveSubnetRoutedVethWanConfig(subnet)
		require.NoError(t, err)
		require.True(t, managed)
		require.NotNil(t, cfg)
		assert.Equal(t, "bond0.2000", cfg.device)
		assert.Equal(t, "117.149.249.1", cfg.gateway.String())
		assert.Equal(t, 2000, cfg.table)
		assert.Equal(t, 12000, cfg.priority)
	})

	t.Run("dual-stack gateway picks IPv4 and explicit wan annotations override", func(t *testing.T) {
		subnet := &kubeovnv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{
				Name: "ext-custom",
				Annotations: map[string]string{
					util.NadMacvlanMasterAnnotation:        "bond1",
					util.VpcNatGatewayWanTableAnnotation:   "2005",
					util.VpcNatGatewayWanGatewayAnnotation: "198.51.100.254",
				},
			},
			Spec: kubeovnv1.SubnetSpec{
				Gateway: "198.51.100.1,fd00::1",
			},
		}
		cfg, managed, err := resolveSubnetRoutedVethWanConfig(subnet)
		require.NoError(t, err)
		require.True(t, managed)
		assert.Equal(t, "bond1", cfg.device)
		assert.Equal(t, "198.51.100.254", cfg.gateway.String())
		assert.Equal(t, 2005, cfg.table)
		assert.Equal(t, 12005, cfg.priority)
	})

	t.Run("plain macvlan without vlan suffix or explicit table is ignored", func(t *testing.T) {
		subnet := &kubeovnv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{
				Name: "ext-plain",
				Annotations: map[string]string{
					util.NadMacvlanMasterAnnotation: "bond1",
				},
			},
			Spec: kubeovnv1.SubnetSpec{
				Gateway: "198.51.100.1",
			},
		}
		cfg, managed, err := resolveSubnetRoutedVethWanConfig(subnet)
		require.NoError(t, err)
		assert.False(t, managed)
		assert.Nil(t, cfg)
	})

	t.Run("reserved linux table is rejected", func(t *testing.T) {
		subnet := &kubeovnv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{
				Name: "ext-reserved",
				Annotations: map[string]string{
					util.VpcNatGatewayWanDeviceAnnotation: "bond0",
					util.VpcNatGatewayWanTableAnnotation:  "254",
				},
			},
			Spec: kubeovnv1.SubnetSpec{
				Gateway: "198.51.100.1",
			},
		}
		_, managed, err := resolveSubnetRoutedVethWanConfig(subnet)
		require.Error(t, err)
		assert.True(t, managed)
	})
}

func TestResolveRoutedVethWanConfigFallback(t *testing.T) {
	nodeIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, nodeIndexer.Add(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "node-1",
		},
	}))

	subnetIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, subnetIndexer.Add(&kubeovnv1.Subnet{
		ObjectMeta: metav1.ObjectMeta{
			Name: "ext-vlan2002",
			Annotations: map[string]string{
				util.NadMacvlanMasterAnnotation: "bond0.2002",
			},
		},
		Spec: kubeovnv1.SubnetSpec{
			Gateway: "117.149.249.1",
		},
	}))

	c := &Controller{
		config:        &Configuration{NodeName: "node-1"},
		nodesLister:   listerv1.NewNodeLister(nodeIndexer),
		subnetsLister: kubeovnlister.NewSubnetLister(subnetIndexer),
	}

	t.Run("pod derives WAN config from external subnet annotation before any EIP exists", func(t *testing.T) {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "vpc-nat-gw-ha-0",
				Namespace: "kube-system",
				Annotations: map[string]string{
					util.VpcNatGatewayExternalAttachmentModeAnnotation: util.NatGwExternalAttachmentModeRoutedVeth,
					util.VpcNatGatewayExternalSubnetAnnotation:         "ext-vlan2002",
				},
			},
		}
		cfg, err := c.resolveRoutedVethWanConfig(pod, nil)
		require.NoError(t, err)
		assert.Equal(t, "bond0.2002", cfg.device)
		assert.Equal(t, "117.149.249.1", cfg.gateway.String())
		assert.Equal(t, 2002, cfg.table)
		assert.Equal(t, 12002, cfg.priority)
	})

	t.Run("pod falls back to EIP external subnet when pod annotation absent", func(t *testing.T) {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "vpc-nat-gw-legacy-0",
				Namespace: "kube-system",
				Annotations: map[string]string{
					util.VpcNatGatewayExternalAttachmentModeAnnotation: util.NatGwExternalAttachmentModeRoutedVeth,
				},
			},
		}
		eips := []*kubeovnv1.IptablesEIP{
			{
				ObjectMeta: metav1.ObjectMeta{Name: "eip-1"},
				Spec:       kubeovnv1.IptablesEIPSpec{ExternalSubnet: "ext-vlan2002", V4ip: "117.149.249.10"},
			},
		}
		cfg, err := c.resolveRoutedVethWanConfig(pod, eips)
		require.NoError(t, err)
		assert.Equal(t, "bond0.2002", cfg.device)
		assert.Equal(t, "117.149.249.1", cfg.gateway.String())
		assert.Equal(t, 2002, cfg.table)
	})

	t.Run("pod annotations override node and subnet defaults", func(t *testing.T) {
		require.NoError(t, nodeIndexer.Update(&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-1",
				Annotations: map[string]string{
					util.VpcNatGatewayWanDeviceAnnotation:  "bond1.2003",
					util.VpcNatGatewayWanGatewayAnnotation: "192.0.2.1",
				},
			},
		}))
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "vpc-nat-gw-override-0",
				Namespace: "kube-system",
				Annotations: map[string]string{
					util.VpcNatGatewayExternalAttachmentModeAnnotation: util.NatGwExternalAttachmentModeRoutedVeth,
					util.VpcNatGatewayExternalSubnetAnnotation:         "ext-vlan2002",
					util.VpcNatGatewayWanDeviceAnnotation:              "bond2.2008",
				},
			},
		}
		cfg, err := c.resolveRoutedVethWanConfig(pod, nil)
		require.NoError(t, err)
		assert.Equal(t, "bond2.2008", cfg.device)
		assert.Equal(t, "192.0.2.1", cfg.gateway.String())
		assert.Equal(t, 2008, cfg.table)
		assert.Equal(t, 12008, cfg.priority)
	})
}

func TestExtractManagedRoutedVethEIPs(t *testing.T) {
	mustCIDR := func(s string) *net.IPNet {
		ip, ipNet, err := net.ParseCIDR(s)
		require.NoError(t, err)
		ipNet.IP = ip
		return ipNet
	}

	rules := []netlink.Rule{
		// Manual rule matching the old shape (from <IPv4>/32 lookup N pref N, N>=100) without our protocol.
		{Src: mustCIDR("192.0.2.70/32"), Table: 1000, Priority: 1000, Protocol: unix.RTPROT_BOOT},
		{Src: mustCIDR("117.149.249.75/32"), Table: 20173, Priority: 20173, Protocol: unix.RTPROT_STATIC},
		{Src: mustCIDR("192.0.2.71/32"), Table: 2002, Priority: 500, Protocol: unix.RTPROT_UNSPEC},
		// Managed rules tagged with routedVethNetlinkProtocol.
		{Src: mustCIDR("192.0.2.80/32"), Table: 2001, Priority: 2001, Protocol: routedVethNetlinkProtocol},
		{Src: mustCIDR("192.0.2.81/32"), Table: 50, Priority: 12050, Protocol: routedVethNetlinkProtocol},
		// Non-/32, IPv6, nil Src, or invalid table should be ignored even with our protocol.
		{Src: mustCIDR("192.0.2.0/24"), Table: 2001, Priority: 2001, Protocol: routedVethNetlinkProtocol},
		{Src: mustCIDR("2001:db8::1/128"), Table: 2001, Priority: 2001, Protocol: routedVethNetlinkProtocol},
		{Src: nil, Table: 2001, Priority: 2001, Protocol: routedVethNetlinkProtocol},
		{Src: mustCIDR("192.0.2.82/32"), Table: 0, Priority: 2001, Protocol: routedVethNetlinkProtocol},
	}

	claimed := extractManagedRoutedVethEIPs(rules)
	assert.Equal(t, map[string]routedVethManagedEIP{
		"192.0.2.80": {wanTable: 2001, priority: 2001},
		"192.0.2.81": {wanTable: 50, priority: 12050},
	}, claimed)
}

func hasRequiredNetnsCaps() bool {
	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var data [2]unix.CapUserData
	if err := unix.Capget(&hdr, &data[0]); err != nil {
		return false
	}
	const requiredMask = (1 << unix.CAP_NET_ADMIN) | (1 << unix.CAP_SYS_ADMIN)
	return (data[0].Effective & requiredMask) == requiredMask
}

func isNetnsPermissionErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) || os.IsPermission(err) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "operation not permitted") || strings.Contains(msg, "permission denied")
}

func TestRoutedVethBootstrapAndCleanupNetns(t *testing.T) {
	if os.Geteuid() != 0 || !hasRequiredNetnsCaps() {
		t.Skip("requires root with CAP_SYS_ADMIN and CAP_NET_ADMIN to create isolated netns")
	}
	resetRoutedVethState(t)

	testNS, err := testutils.NewNS()
	if isNetnsPermissionErr(err) {
		t.Skipf("skipping isolated netns test without mount/namespace privileges: %v", err)
	}
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = testNS.Close()
		_ = testutils.UnmountNS(testNS)
	})

	err = testNS.Do(func(_ ns.NetNS) error {
		wanLink := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "wan0"}}
		require.NoError(t, netlink.LinkAdd(wanLink))
		require.NoError(t, netlink.LinkSetUp(wanLink))
		require.NoError(t, netlink.AddrAdd(wanLink, &netlink.Addr{
			IPNet: &net.IPNet{IP: net.ParseIP("198.51.100.2"), Mask: net.CIDRMask(24, 32)},
		}))

		vethDummy := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "hveth0"}}
		require.NoError(t, netlink.LinkAdd(vethDummy))
		require.NoError(t, netlink.LinkSetUp(vethDummy))
		require.NoError(t, netlink.AddrAdd(vethDummy, &netlink.Addr{
			IPNet: &net.IPNet{IP: net.ParseIP("169.254.192.1"), Mask: net.CIDRMask(30, 32)},
		}))

		// 1. Pre-existing manual rules & routes (must never be claimed or deleted).
		manual1000IP := &net.IPNet{IP: net.ParseIP("192.0.2.70"), Mask: net.CIDRMask(32, 32)}
		manual1000Rule := netlink.NewRule()
		manual1000Rule.Family = netlink.FAMILY_V4
		manual1000Rule.Src = manual1000IP
		manual1000Rule.Table = 1000
		manual1000Rule.Priority = 1000
		require.NoError(t, netlink.RuleAdd(manual1000Rule))
		require.NoError(t, netlink.RouteReplace(&netlink.Route{
			LinkIndex: wanLink.Attrs().Index,
			Dst:       &net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)},
			Gw:        net.ParseIP("198.51.100.1"),
			Table:     1000,
			Protocol:  netlink.RouteProtocol(unix.RTPROT_STATIC),
		}))
		for _, table := range []int{0, 1000} {
			require.NoError(t, netlink.RouteReplace(&netlink.Route{
				LinkIndex: vethDummy.Attrs().Index,
				Dst:       manual1000IP,
				Gw:        net.ParseIP("169.254.192.2"),
				Table:     table,
				Flags:     int(netlink.FLAG_ONLINK),
				Protocol:  netlink.RouteProtocol(unix.RTPROT_STATIC),
			}))
		}

		// Manual rule sharing the exact same Src/Table/Priority as an inactive or colliding rule (with explicit RTPROT_STATIC).
		manual20173IP := &net.IPNet{IP: net.ParseIP("117.149.249.75"), Mask: net.CIDRMask(32, 32)}
		manual20173Rule := netlink.NewRule()
		manual20173Rule.Family = netlink.FAMILY_V4
		manual20173Rule.Src = manual20173IP
		manual20173Rule.Table = 20173
		manual20173Rule.Priority = 20173
		manual20173Rule.Protocol = unix.RTPROT_STATIC
		require.NoError(t, netlink.RuleAdd(manual20173Rule))
		require.NoError(t, netlink.RouteReplace(&netlink.Route{
			LinkIndex: wanLink.Attrs().Index,
			Dst:       &net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)},
			Gw:        net.ParseIP("198.51.100.1"),
			Table:     20173,
			Protocol:  netlink.RouteProtocol(unix.RTPROT_STATIC),
		}))

		// Manual rule inside an active routed-veth table (2002) at a different priority.
		manualActiveTableIP := &net.IPNet{IP: net.ParseIP("192.0.2.91"), Mask: net.CIDRMask(32, 32)}
		manualActiveTableRule := netlink.NewRule()
		manualActiveTableRule.Family = netlink.FAMILY_V4
		manualActiveTableRule.Src = manualActiveTableIP
		manualActiveTableRule.Table = 2002
		manualActiveTableRule.Priority = 500
		require.NoError(t, netlink.RuleAdd(manualActiveTableRule))

		// 2. Stale routed-veth EIP (192.0.2.80 in table 2001) left before restart.
		staleCfg := &routedVethWanConfig{
			device:   "wan0",
			gateway:  net.ParseIP("198.51.100.1"),
			table:    2001,
			priority: 2001,
		}
		stalePodNet1IP := net.ParseIP("169.254.192.2")
		require.NoError(t, ensureRoutedVethTableRoutes(vethDummy.Attrs().Index, stalePodNet1IP, wanLink.Attrs().Index, staleCfg))
		require.NoError(t, ensureRoutedVethEIPRouting(net.ParseIP("192.0.2.80"), stalePodNet1IP, vethDummy.Attrs().Index, staleCfg))

		// 3. Active routed-veth EIP (192.0.2.90 in table 2002), plus collision check with same Src/Table/Priority manual rule.
		manualSameShapeRule := netlink.NewRule()
		manualSameShapeRule.Family = netlink.FAMILY_V4
		manualSameShapeRule.Src = &net.IPNet{IP: net.ParseIP("192.0.2.90"), Mask: net.CIDRMask(32, 32)}
		manualSameShapeRule.Table = 2002
		manualSameShapeRule.Priority = 2002
		require.NoError(t, netlink.RuleAdd(manualSameShapeRule))

		activeCfg := &routedVethWanConfig{
			device:   "wan0",
			gateway:  net.ParseIP("198.51.100.1"),
			table:    2002,
			priority: 2002,
		}
		require.NoError(t, ensureRoutedVethTableRoutes(vethDummy.Attrs().Index, stalePodNet1IP, wanLink.Attrs().Index, activeCfg))
		require.NoError(t, ensureRoutedVethEIPRouting(net.ParseIP("192.0.2.90"), stalePodNet1IP, vethDummy.Attrs().Index, activeCfg))

		routedVethMu.Lock()
		managedRoutedVethEIPs["192.0.2.90"] = routedVethManagedEIP{wanTable: 2002, priority: 2002}
		routedVethMu.Unlock()

		c := &Controller{config: &Configuration{NodeName: "test-node"}}
		desiredEIPs := map[string]routedVethManagedEIP{
			"192.0.2.90": {wanTable: 2002, priority: 2002},
		}
		activeTables := map[int]bool{2002: true}

		c.bootstrapManagedRoutedVethEIPs()
		cleanupStaleRoutedVethEIPs(desiredEIPs, activeTables)

		rules, err := netlink.RuleList(netlink.FAMILY_V4)
		require.NoError(t, err)

		hasRule := func(ruleList []netlink.Rule, src string, table, priority int, proto uint8) bool {
			for _, r := range ruleList {
				if r.Src != nil && r.Src.String() == src && r.Table == table && r.Priority == priority && r.Protocol == proto {
					return true
				}
			}
			return false
		}

		// Manual rules must remain untouched.
		assert.True(t, hasRule(rules, "192.0.2.70/32", 1000, 1000, unix.RTPROT_UNSPEC))
		assert.True(t, hasRule(rules, "117.149.249.75/32", 20173, 20173, unix.RTPROT_STATIC))
		assert.True(t, hasRule(rules, "192.0.2.91/32", 2002, 500, unix.RTPROT_UNSPEC))
		assert.True(t, hasRule(rules, "192.0.2.90/32", 2002, 2002, unix.RTPROT_UNSPEC))
		// Active routed-veth rule must remain.
		assert.True(t, hasRule(rules, "192.0.2.90/32", 2002, 2002, routedVethNetlinkProtocol))
		// Stale routed-veth rule must be deleted.
		assert.False(t, hasRule(rules, "192.0.2.80/32", 2001, 2001, routedVethNetlinkProtocol))

		// Manual default routes in tables 1000 & 20173 and /32 routes for 192.0.2.70 must remain.
		routes1000, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: 1000}, netlink.RT_FILTER_TABLE)
		require.NoError(t, err)
		assert.GreaterOrEqual(t, len(routes1000), 2)

		routes20173, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: 20173}, netlink.RT_FILTER_TABLE)
		require.NoError(t, err)
		assert.Len(t, routes20173, 1)

		// Stale routed-veth EIP /32 routes in main and 2001, and default route in 2001, must be gone.
		staleMainRoutes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{
			Dst:   &net.IPNet{IP: net.ParseIP("192.0.2.80"), Mask: net.CIDRMask(32, 32)},
			Table: unix.RT_TABLE_MAIN,
		}, netlink.RT_FILTER_DST|netlink.RT_FILTER_TABLE)
		require.NoError(t, err)
		assert.Empty(t, staleMainRoutes)

		routes2001, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: 2001}, netlink.RT_FILTER_TABLE)
		require.NoError(t, err)
		for _, rt := range routes2001 {
			assert.NotEqual(t, netlink.RouteProtocol(routedVethNetlinkProtocol), rt.Protocol, "stale routed-veth route %v in table 2001 should be removed", rt.Dst)
		}

		// Active routed-veth table 2002 default route must still exist with routedVethNetlinkProtocol.
		routes2002, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: 2002}, netlink.RT_FILTER_TABLE)
		require.NoError(t, err)
		foundActiveDefault := false
		for _, rt := range routes2002 {
			if (rt.Dst == nil || rt.Dst.String() == "0.0.0.0/0") && rt.Protocol == netlink.RouteProtocol(routedVethNetlinkProtocol) {
				foundActiveDefault = true
			}
		}
		assert.True(t, foundActiveDefault)

		// Cleanup 192.0.2.90: only the routedVethNetlinkProtocol rule should be deleted, preserving the manual RTPROT_UNSPEC rule.
		cleanupStaleRoutedVethEIPs(map[string]routedVethManagedEIP{}, map[int]bool{})
		rulesAfterCleanup, err := netlink.RuleList(netlink.FAMILY_V4)
		require.NoError(t, err)
		assert.False(t, hasRule(rulesAfterCleanup, "192.0.2.90/32", 2002, 2002, routedVethNetlinkProtocol))
		assert.True(t, hasRule(rulesAfterCleanup, "192.0.2.90/32", 2002, 2002, unix.RTPROT_UNSPEC))
		return nil
	})
	require.NoError(t, err)
}
func TestRoutedVethSubnetOutboundAndCleanupNetns(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("requires root privileges to create isolated netns")
	}
	resetRoutedVethState(t)

	testNS, err := testutils.NewNS()
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = testNS.Close()
		_ = testutils.UnmountNS(testNS)
	})

	err = testNS.Do(func(_ ns.NetNS) error {
		wanLink := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "dummy0.2000"}}
		require.NoError(t, netlink.LinkAdd(wanLink))
		require.NoError(t, netlink.LinkSetUp(wanLink))
		require.NoError(t, netlink.AddrAdd(wanLink, &netlink.Addr{
			IPNet: &net.IPNet{IP: net.ParseIP("198.51.100.2"), Mask: net.CIDRMask(24, 32)},
		}))

		// Pre-existing manual default route in another table must stay untouched.
		require.NoError(t, netlink.RouteReplace(&netlink.Route{
			LinkIndex: wanLink.Attrs().Index,
			Dst:       &net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)},
			Gw:        net.ParseIP("198.51.100.254"),
			Table:     20173,
			Flags:     int(netlink.FLAG_ONLINK),
			Protocol:  unix.RTPROT_STATIC,
		}))

		extSubnet := &kubeovnv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{
				Name: "ext-vlan2000",
				Annotations: map[string]string{
					util.NadMacvlanMasterAnnotation: "dummy0.2000",
				},
			},
			Spec: kubeovnv1.SubnetSpec{
				Gateway: "198.51.100.1",
			},
		}

		subnetIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		require.NoError(t, subnetIndexer.Add(extSubnet))
		podIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
		eipIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})

		c := &Controller{
			config:             &Configuration{NodeName: "test-node"},
			subnetsLister:      kubeovnlister.NewSubnetLister(subnetIndexer),
			podsLister:         listerv1.NewPodLister(podIndexer),
			iptablesEipsLister: kubeovnlister.NewIptablesEIPLister(eipIndexer),
		}

		// 1. Subnet creation installs table 2000 default route even with zero Pods and zero EIPs.
		require.NoError(t, c.reconcileRoutedVethSubnet(&subnetEvent{newObj: extSubnet}))

		routes2000, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: 2000}, netlink.RT_FILTER_TABLE)
		require.NoError(t, err)
		require.Len(t, routes2000, 1)
		assert.Equal(t, "198.51.100.1", routes2000[0].Gw.String())
		assert.Equal(t, netlink.RouteProtocol(routedVethNetlinkProtocol), routes2000[0].Protocol)

		// 2. Reconciling routed-veth with no local Pods/EIPs (or after EIP deletion) preserves Subnet table 2000.
		routedVethMu.Lock()
		managedRoutedVethEIPs["198.51.100.10"] = routedVethManagedEIP{wanTable: 2000, priority: 12000}
		routedVethMu.Unlock()

		c.reconcileNatGwRoutedVeth()
		routes2000, err = netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: 2000}, netlink.RT_FILTER_TABLE)
		require.NoError(t, err)
		require.Len(t, routes2000, 1)

		// 3. Deleting the Subnet removes table 2000 default route while keeping manual table 20173 untouched.
		require.NoError(t, subnetIndexer.Delete(extSubnet))
		require.NoError(t, c.reconcileRoutedVethSubnet(&subnetEvent{oldObj: extSubnet}))

		routes2000, err = netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: 2000}, netlink.RT_FILTER_TABLE)
		require.NoError(t, err)
		assert.Empty(t, routes2000)

		routes20173, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: 20173}, netlink.RT_FILTER_TABLE)
		require.NoError(t, err)
		assert.Len(t, routes20173, 1)
		return nil
	})
	require.NoError(t, err)
}
