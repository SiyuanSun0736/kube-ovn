package daemon

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netns"
	"golang.org/x/sys/unix"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/utils/ptr"

	ovn "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	listers "github.com/kubeovn/kube-ovn/pkg/client/listers/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

// Run only with the disposable host/next-hop namespaces configured by the fixture.
// The API is in memory; route, selector and ARP operations hit the real kernel.
func TestRoutedWANNetns(t *testing.T) {
	ns := os.Getenv("ROUTED_WAN_TEST_NS")
	if ns == "" {
		t.Skip("requires isolated WAN fixture")
	}
	current, err := os.Stat("/proc/self/ns/net")
	require.NoError(t, err)
	target, err := os.Stat(ns)
	require.NoError(t, err)
	initNS, err := os.Stat("/proc/1/ns/net")
	require.NoError(t, err)
	require.True(t, os.SameFile(current, target) && !os.SameFile(current, initNS))
	const a, b = "192.0.2.8", "192.0.2.9"
	const one = `[{"prefix":"192.0.2.8/32","priority":2100,"table":501}]`
	const both = `[{"prefix":"192.0.2.8/32","priority":2100,"table":501},{"prefix":"192.0.2.9/32","priority":2200,"table":502}]`
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "vpc-nat-gw-lab-0", Namespace: "lab", UID: "wan-lab",
			Labels: map[string]string{util.VpcNatGatewayNameLabel: "lab", util.VpcNatGatewayLabel: "true"},
			Annotations: map[string]string{
				util.VpcNatGatewayInitAnnotation: "true", util.NatGwRoutedNADAnnotation: "transit",
				nadv1.NetworkStatusAnnot: `[{"name":"lab/transit","interface":"net1","ips":["169.254.231.18"]}]`,
			},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "vpc-nat-gw-lab", Controller: ptr.To(true)}},
		},
		Spec: corev1.PodSpec{NodeName: "lab"}, Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	client := fake.NewSimpleClientset(pod.DeepCopy())
	pi, ni, ei := newHealthIndex(), newHealthIndex(), newHealthIndex()
	require.NoError(t, pi.Add(pod))
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "lab", Annotations: map[string]string{}}}
	require.NoError(t, ni.Add(n))
	for _, vip := range []string{a, b} {
		require.NoError(t, ei.Add(&ovn.IptablesEIP{ObjectMeta: metav1.ObjectMeta{Name: vip}, Spec: ovn.IptablesEIPSpec{NatGwDp: "lab", Namespace: "lab", V4ip: vip}, Status: ovn.IptablesEIPStatus{Ready: true, IP: vip}}))
	}
	c := &Controller{config: &Configuration{NodeName: "lab", KubeClient: client}, podsLister: corelisters.NewPodLister(pi), nodesLister: corelisters.NewNodeLister(ni), iptablesEipsLister: listers.NewIptablesEIPLister(ei)}
	check := func(name, config string, wantA, wantB bool) {
		t.Helper()
		n = n.DeepCopy()
		n.Annotations[routedWANAnnotation] = config
		require.NoError(t, ni.Update(n))
		c.reconcileRoutedEIPs()
		p, err := client.CoreV1().Pods("lab").Get(t.Context(), pod.Name, metav1.GetOptions{})
		require.NoError(t, err)
		require.Equal(t, wantA, util.RoutedVIPHealthy(p, a), name)
		require.Equal(t, wantB, util.RoutedVIPHealthy(p, b), name)
		require.NoError(t, pi.Update(p))
		t.Logf("%s: %s", name, p.Annotations[util.RoutedVIPHealthAnnotation])
	}
	check("complete", both, true, true)
	// The fixture puts the Pod-side veth in the sibling -p namespace.
	peerNS, err := netns.GetFromPath(filepath.Clean(strings.TrimSuffix(ns, "-h") + "-p"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = peerNS.Close() })
	peerHandle, err := netlink.NewHandleAt(peerNS, unix.NETLINK_ROUTE)
	require.NoError(t, err)
	t.Cleanup(peerHandle.Close)
	const transit = "korva9fee710"
	peer, err := peerHandle.LinkByName(transit)
	require.NoError(t, err)
	host, err := netlink.LinkByName(transit)
	require.NoError(t, err)
	require.True(t, ownedRoutedLink(host))
	require.Equal(t, host.Attrs().Index, peer.Attrs().ParentIndex)
	require.NoError(t, peerHandle.LinkSetDown(peer))
	check("Pod peer down, both WANs reachable", both, false, false)
	require.NoError(t, peerHandle.LinkSetUp(peer))
	check("Pod peer restored", both, true, true)
	check("omit one", one, true, false)
	check("bad JSON", "!", false, false)
	check("no config", "", false, false)
	check("restored", both, true, true)
	link, err := netlink.LinkByName("wan-b")
	require.NoError(t, err)
	route := netlink.Route{LinkIndex: link.Attrs().Index, Table: 502, Gw: net.ParseIP("198.51.100.6").To4()}
	require.NoError(t, netlink.RouteDel(&route))
	check("lost default", both, true, false)
	require.NoError(t, netlink.RouteAdd(&route))
	check("restored default", both, true, true)
	// The backup is reachable, but a lower-metric blackhole is the installed default.
	require.NoError(t, netlink.RouteDel(&route))
	route.Priority = 200
	require.NoError(t, netlink.RouteAdd(&route))
	blackhole := netlink.Route{Dst: &net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)}, Table: 502, Type: unix.RTN_BLACKHOLE, Family: netlink.FAMILY_V4, Priority: 100}
	require.NoError(t, netlink.RouteAdd(&blackhole))
	check("reachable backup behind blackhole", both, true, false)
	require.NoError(t, netlink.RouteDel(&blackhole))
	check("backup now preferred", both, true, true)
	check("explicit main", `[{"prefix":"0.0.0.0/0","priority":2100,"table":254}]`, true, true)
	check("remove opt-in", "", false, false)
}

func newHealthIndex() cache.Indexer {
	return cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
}
