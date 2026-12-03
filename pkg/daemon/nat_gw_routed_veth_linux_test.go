//go:build linux

package daemon

import (
	"errors"
	"net"
	"strings"
	"testing"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/containernetworking/plugins/pkg/testutils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	kubeovnlister "github.com/kubeovn/kube-ovn/pkg/client/listers/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func isNetnsPermissionErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "operation not permitted") || strings.Contains(msg, "permission denied")
}

func TestDeriveRoutedVethTransportPair(t *testing.T) {
	seen := make(map[string]int)
	for ifindex := 1; ifindex <= 500; ifindex++ {
		hostIP, podIP := deriveRoutedVethTransportPair(ifindex)
		if hostIP == nil || podIP == nil {
			t.Fatalf("ifindex=%d returned nil IP", ifindex)
		}
		if hostIP.Equal(podIP) {
			t.Fatalf("ifindex=%d: hostIP and podIP must differ (%s)", ifindex, hostIP)
		}
		if prev, exists := seen[hostIP.String()]; exists {
			t.Fatalf("ifindex=%d collided with ifindex=%d on hostIP %s", ifindex, prev, hostIP)
		}
		seen[hostIP.String()] = ifindex
		_, subnet, err := net.ParseCIDR(hostIP.String() + "/30")
		if err != nil {
			t.Fatalf("ifindex=%d: parse CIDR: %v", ifindex, err)
		}
		if !subnet.Contains(podIP) {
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

func TestResolvePtpSubnetRoutedVethConfig(t *testing.T) {
	t.Run("ptp vlan wan_device derives device, gateway, cidr and table", func(t *testing.T) {
		subnet := &kubeovnv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{
				Name: "ext-ptp-vlan2000",
				Labels: map[string]string{
					util.NadPtpTypeLabel: "true",
				},
				Annotations: map[string]string{
					util.VpcNatGatewayWanDeviceAnnotation: "bond0.2000",
				},
			},
			Spec: kubeovnv1.SubnetSpec{
				Provider:  "natgw-ptp.kube-system",
				CIDRBlock: "198.51.100.0/24",
				Gateway:   "198.51.100.1",
			},
		}
		cfg, managed, err := resolvePtpSubnetRoutedVethConfig(subnet)
		require.NoError(t, err)
		require.True(t, managed)
		require.NotNil(t, cfg)
		assert.Equal(t, "bond0.2000", cfg.device)
		assert.Equal(t, "198.51.100.0/24", cfg.cidr.String())
		assert.Equal(t, "198.51.100.1", cfg.gateway.String())
		assert.Equal(t, 2000, cfg.table)
		assert.Equal(t, 12000, cfg.priority)
	})

	t.Run("explicit wan_table and wan_gateway override defaults", func(t *testing.T) {
		subnet := &kubeovnv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{
				Name: "ext-ptp-explicit",
				Labels: map[string]string{
					util.NadPtpTypeLabel: "true",
				},
				Annotations: map[string]string{
					util.VpcNatGatewayWanDeviceAnnotation:  "eth1",
					util.VpcNatGatewayWanTableAnnotation:   "2050",
					util.VpcNatGatewayWanGatewayAnnotation: "192.0.2.254",
				},
			},
			Spec: kubeovnv1.SubnetSpec{
				Provider:  "natgw-ptp.kube-system",
				CIDRBlock: "192.0.2.0/24",
				Gateway:   "192.0.2.1",
			},
		}
		cfg, managed, err := resolvePtpSubnetRoutedVethConfig(subnet)
		require.NoError(t, err)
		require.True(t, managed)
		assert.Equal(t, "eth1", cfg.device)
		assert.Equal(t, "192.0.2.254", cfg.gateway.String())
		assert.Equal(t, 2050, cfg.table)
		assert.Equal(t, 12050, cfg.priority)
	})

	t.Run("non-vlan wan_device without wan_table returns error", func(t *testing.T) {
		subnet := &kubeovnv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{
				Name: "ext-ptp-no-table",
				Labels: map[string]string{
					util.NadPtpTypeLabel: "true",
				},
				Annotations: map[string]string{
					util.VpcNatGatewayWanDeviceAnnotation: "eth1",
				},
			},
			Spec: kubeovnv1.SubnetSpec{
				CIDRBlock: "192.0.2.0/24",
				Gateway:   "192.0.2.1",
			},
		}
		cfg, managed, err := resolvePtpSubnetRoutedVethConfig(subnet)
		require.Error(t, err)
		assert.True(t, managed)
		assert.Nil(t, cfg)
	})

	t.Run("macvlan subnet is ignored", func(t *testing.T) {
		subnet := &kubeovnv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{
				Name: "ext-macvlan-2002",
				Labels: map[string]string{
					util.NadMacvlanTypeLabel: "true",
				},
				Annotations: map[string]string{
					util.NadMacvlanMasterAnnotation:       "bond0.2002",
					util.VpcNatGatewayWanDeviceAnnotation: "bond0.2002",
				},
			},
			Spec: kubeovnv1.SubnetSpec{
				CIDRBlock: "198.51.100.0/24",
				Gateway:   "198.51.100.1",
			},
		}
		cfg, managed, err := resolvePtpSubnetRoutedVethConfig(subnet)
		require.NoError(t, err)
		assert.False(t, managed)
		assert.Nil(t, cfg)
	})

	t.Run("subnet without wan_device is ignored", func(t *testing.T) {
		subnet := &kubeovnv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{Name: "ovn-default"},
			Spec: kubeovnv1.SubnetSpec{
				CIDRBlock: "10.16.0.0/16",
				Gateway:   "10.16.0.1",
			},
		}
		cfg, managed, err := resolvePtpSubnetRoutedVethConfig(subnet)
		require.NoError(t, err)
		assert.False(t, managed)
		assert.Nil(t, cfg)
	})
}

func TestRoutedVethStatelessSubnetNetns(t *testing.T) {
	hasRule := func(rules []netlink.Rule, src, dst string, table, priority, suppress int, proto uint8) bool {
		for _, r := range rules {
			rSrc := ""
			if r.Src != nil {
				rSrc = r.Src.String()
			}
			rDst := ""
			if r.Dst != nil {
				rDst = r.Dst.String()
			}
			if rSrc == src && rDst == dst && r.Table == table && r.Priority == priority && r.SuppressPrefixlen == suppress && r.Protocol == proto {
				return true
			}
		}
		return false
	}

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
		if loLink, err := netlink.LinkByName("lo"); err == nil {
			_ = netlink.LinkSetUp(loLink)
		}
		wanLink := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "bond0.2000"}}
		if err := netlink.LinkAdd(wanLink); err != nil {
			if isNetnsPermissionErr(err) {
				t.Skipf("skipping isolated netns test without CAP_NET_ADMIN: %v", err)
			}
			require.NoError(t, err)
		}
		require.NoError(t, netlink.LinkSetUp(wanLink))

		// Manual rule & foreign default route in table 20173 must never be touched.
		manualRule := netlink.NewRule()
		manualRule.Family = netlink.FAMILY_V4
		manualRule.Src = &net.IPNet{IP: net.ParseIP("117.149.249.75"), Mask: net.CIDRMask(32, 32)}
		manualRule.Table = 20173
		manualRule.Priority = 20173
		require.NoError(t, netlink.RuleAdd(manualRule))

		subnetIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		// Legacy macvlan subnet (like las-ssh-gateway-external) sharing bond0.2000 must be ignored.
		sshSubnet := &kubeovnv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{
				Name: "las-ssh-gateway-external",
				Labels: map[string]string{
					util.NadMacvlanTypeLabel: "true",
				},
				Annotations: map[string]string{
					util.NadMacvlanMasterAnnotation: "bond0.2000",
				},
			},
			Spec: kubeovnv1.SubnetSpec{
				CIDRBlock: "100.64.16.0/24",
				Gateway:   "100.64.16.1",
			},
		}
		require.NoError(t, subnetIndexer.Add(sshSubnet))

		extSubnet := &kubeovnv1.Subnet{
			ObjectMeta: metav1.ObjectMeta{
				Name: "ext-ptp-2000",
				Labels: map[string]string{
					util.NadPtpTypeLabel: "true",
				},
				Annotations: map[string]string{
					util.VpcNatGatewayWanDeviceAnnotation: "bond0.2000",
				},
			},
			Spec: kubeovnv1.SubnetSpec{
				Provider:  "natgw-ptp.kube-system",
				CIDRBlock: "198.51.100.0/24",
				Gateway:   "198.51.100.1",
			},
		}
		require.NoError(t, subnetIndexer.Add(extSubnet))

		c := &Controller{
			config:        &Configuration{NodeName: "test-node"},
			subnetsLister: kubeovnlister.NewSubnetLister(subnetIndexer),
		}

		// 1. Reconcile creates suppress_prefixlength=31 rule, CIDR rule, and table 2000 default route for ptp subnet,
		// while ignoring macvlan subnet las-ssh-gateway-external.
		c.reconcileRoutedVethSubnets()

		rules, err := netlink.RuleList(netlink.FAMILY_V4)
		require.NoError(t, err)
		assert.True(t, hasRule(rules, "198.51.100.0/24", "198.51.100.0/24", unix.RT_TABLE_MAIN, 11999, 31, routedVethNetlinkProtocol))
		assert.True(t, hasRule(rules, "198.51.100.0/24", "", 2000, 12000, -1, routedVethNetlinkProtocol))
		assert.False(t, hasRule(rules, "100.64.16.0/24", "", 2000, 12000, -1, routedVethNetlinkProtocol))
		assert.True(t, hasRule(rules, "117.149.249.75/32", "", 20173, 20173, -1, unix.RTPROT_UNSPEC))

		routes2000, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: 2000}, netlink.RT_FILTER_TABLE)
		require.NoError(t, err)
		require.Len(t, routes2000, 1)
		assert.Equal(t, "198.51.100.1", routes2000[0].Gw.String())
		assert.Equal(t, netlink.RouteProtocol(routedVethNetlinkProtocol), routes2000[0].Protocol)

		// 2. Deleting subnet statelessly removes proto 198 rules and default route, preserving manual rule.
		require.NoError(t, subnetIndexer.Delete(extSubnet))
		c.reconcileRoutedVethSubnets()

		rulesAfter, err := netlink.RuleList(netlink.FAMILY_V4)
		require.NoError(t, err)
		assert.False(t, hasRule(rulesAfter, "198.51.100.0/24", "198.51.100.0/24", unix.RT_TABLE_MAIN, 11999, 31, routedVethNetlinkProtocol))
		assert.False(t, hasRule(rulesAfter, "198.51.100.0/24", "", 2000, 12000, -1, routedVethNetlinkProtocol))
		assert.True(t, hasRule(rulesAfter, "117.149.249.75/32", "", 20173, 20173, -1, unix.RTPROT_UNSPEC))

		routes2000After, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Table: 2000}, netlink.RT_FILTER_TABLE)
		require.NoError(t, err)
		assert.Empty(t, routes2000After)
		return nil
	})
	require.NoError(t, err)
}
