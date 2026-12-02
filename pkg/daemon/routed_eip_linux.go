package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	"github.com/kubeovn/kube-ovn/pkg/util"
)

// Only reconcile IPv4 main-table host routes on links owned by the routed CNI.
const routedEIPProtocol = util.RoutedEIPProtocol

func ownedRoutedLink(link netlink.Link) bool {
	return link.Type() == "veth" && link.Attrs().MasterIndex == 0 && strings.HasPrefix(link.Attrs().Alias, "kube-ovn:routed:")
}

func (c *Controller) reconcileRoutedEIPs() {
	pods, err := c.podsLister.List(labels.SelectorFromSet(labels.Set{util.VpcNatGatewayLabel: "true"}))
	if err != nil {
		klog.Errorf("list local gateways for routed EIPs: %v", err)
		return
	}
	local := make(map[string]*corev1.Pod)
	for _, p := range pods {
		if util.IsRoutedGatewayMember(p) && p.Spec.NodeName == c.config.NodeName && p.DeletionTimestamp == nil && p.Status.Phase == corev1.PodRunning && p.Annotations[util.VpcNatGatewayInitAnnotation] == "true" {
			local[p.Namespace+"/"+getNatGwNameFromPod(p)] = p
		}
	}
	observed := time.Now()
	health := make(map[*corev1.Pod][]string)
	defer func() { c.publishRoutedHealth(local, health, observed) }()
	routes, err := netlink.RouteListFiltered(netlink.FAMILY_V4, &netlink.Route{Protocol: routedEIPProtocol, Table: unix.RT_TABLE_MAIN}, netlink.RT_FILTER_PROTOCOL|netlink.RT_FILTER_TABLE)
	if err != nil {
		klog.Errorf("list routed EIP routes on %s: %v", c.config.NodeName, err)
		return
	}
	node, err := c.nodesLister.Get(c.config.NodeName)
	if err != nil {
		klog.Errorf("read routed WAN configuration for node %s: %v", c.config.NodeName, err)
		return
	}
	wans, err := parseRoutedWAN(node.Annotations[routedWANAnnotation])
	if err != nil {
		klog.Errorf("invalid routed WAN configuration for node %s: %v", node.Name, err)
		return
	}
	wanRules := make(map[vipWANRule]bool)
	if len(local) == 0 && len(routes) == 0 {
		syncWANRules(node.Name, wanRules)
		return
	}
	eips, err := c.iptablesEipsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("list EIPs on %s: %v", c.config.NodeName, err)
		return
	}
	candidates := make(map[netip.Addr]*corev1.Pod)
	tableHealth := make(map[int]bool)
	keep := make(map[string]bool)
	for _, e := range eips {
		ns := e.Spec.Namespace
		if ns == "" {
			ns = c.config.PodNamespace
		}
		p := local[ns+"/"+e.Spec.NatGwDp]
		if p == nil || !e.Status.Ready || e.DeletionTimestamp != nil {
			continue
		}
		vip, err := netip.ParseAddr(e.Status.IP)
		if err != nil || !vip.Is4() || e.Spec.V4ip != vip.String() {
			continue
		}
		keep[vip.String()] = true
		dev, linkUp, err := ensureRoutedEIP(p, vip)
		if err != nil {
			klog.Errorf("sync routed EIP %s (%s) for gateway %s/%s: %v", e.Name, vip, ns, p.Name, err)
			continue
		}
		var usable bool
		for _, rule := range wantedWANRules(wans, vip, dev) {
			if rule.iif != "" {
				ok, checked := tableHealth[rule.table]
				if !checked {
					ok = checkRoutedWANGateway(node.Name, rule.table)
					tableHealth[rule.table] = ok
				}
				usable = ok
			}
			wanRules[rule] = true
		}
		if linkUp && usable {
			candidates[vip] = p
		}
	}
	for vip := range syncWANRules(node.Name, wanRules) {
		if p := candidates[vip]; p != nil {
			health[p] = append(health[p], vip.String())
		}
	}
	for _, r := range routes {
		if r.Dst == nil || keep[r.Dst.IP.String()] {
			continue
		}
		ones, bits := r.Dst.Mask.Size()
		if ones != 32 || bits != 32 {
			continue
		}
		link, err := netlink.LinkByIndex(r.LinkIndex)
		if err != nil || !ownedRoutedLink(link) {
			continue
		}
		if err := netlink.RouteDel(&r); err != nil {
			klog.Errorf("delete stale routed EIP %s dev %s: %v", r.Dst, link.Attrs().Name, err)
		}
	}
}

func (c *Controller) publishRoutedHealth(local map[string]*corev1.Pod, health map[*corev1.Pod][]string, observed time.Time) {
	for _, p := range local {
		vips := health[p]
		slices.Sort(vips)
		value := util.RoutedVIPHealthValue(p, vips, observed)
		legacy := strings.Join(append([]string{string(p.UID)}, vips...), " ")
		if p.Annotations[util.RoutedVIPHealthAnnotation] == value && p.Annotations[util.LegacyRoutedVIPHealthAnnotation] == legacy {
			continue
		}
		// The immutable UID precondition prevents an old observation from overwriting a replacement Pod's lease.
		data, err := json.Marshal(map[string]any{"metadata": map[string]any{"uid": p.UID, "annotations": map[string]string{
			util.LegacyRoutedVIPHealthAnnotation: legacy,
			util.RoutedVIPHealthAnnotation:       value,
		}}})
		if err == nil {
			_, err = c.config.KubeClient.CoreV1().Pods(p.Namespace).Patch(context.Background(), p.Name, types.MergePatchType, data, metav1.PatchOptions{})
		}
		if err != nil {
			klog.Errorf("publish WAN health on %s for %s/%s uid %s VIPs %v: %v", c.config.NodeName, p.Namespace, p.Name, p.UID, vips, err)
		}
	}
}

func ensureRoutedEIP(p *corev1.Pod, vip netip.Addr) (string, bool, error) {
	peer, err := util.RoutedGatewayPeer(p)
	if err != nil {
		return "", false, err
	}
	prefix := netip.PrefixFrom(peer, 30).Masked()
	dev := fmt.Sprintf("korv%x", prefix.Addr().As4())
	link, err := netlink.LinkByName(dev)
	if err != nil {
		return "", false, err
	}
	if !ownedRoutedLink(link) {
		return "", false, fmt.Errorf("%s is not a routed CNI link", dev)
	}
	// A veth loses carrier when the peer in the Pod goes down. Keep its WAN
	// selectors desired, but withhold the VIP lease until the pair is up again.
	attrs := link.Attrs()
	if attrs.Flags&net.FlagUp == 0 || attrs.RawFlags&unix.IFF_LOWER_UP == 0 {
		return dev, false, nil
	}
	return dev, true, netlink.RouteReplace(&netlink.Route{Dst: &net.IPNet{IP: vip.AsSlice(), Mask: net.CIDRMask(32, 32)}, Gw: peer.AsSlice(), LinkIndex: link.Attrs().Index, Protocol: routedEIPProtocol, Table: unix.RT_TABLE_MAIN})
}
