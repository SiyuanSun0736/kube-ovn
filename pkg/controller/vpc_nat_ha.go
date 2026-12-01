package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	ovn "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func (c *Controller) haMapping(g *ovn.VpcNatGateway) (*ovn.IptablesEIP, []string, error) {
	sub, err := c.subnetsLister.Get(util.GetNatGwExternalNetwork(g.Spec.ExternalSubnets))
	if err != nil {
		return nil, nil, err
	}
	if c.netAttachLister == nil {
		return nil, nil, fmt.Errorf("gateway %s: NAD informer unavailable", g.Name)
	}
	if err := validateNATGatewayHAExternalSubnet(g.Name, sub); err != nil {
		return nil, nil, err
	}
	ns, name, err := c.getExternalSubnetNad(g)
	if err != nil {
		return nil, nil, err
	}
	nad, err := c.netAttachLister.NetworkAttachmentDefinitions(ns).Get(name)
	if err != nil {
		return nil, nil, err
	}
	data := []byte(nad.Spec.Config)
	conf, err := loadNetConf(data)
	if err != nil {
		return nil, nil, err
	}
	disabled, err := attachmentIPAMDisabled(data, conf)
	if err != nil {
		return nil, nil, err
	}
	if !util.IsOvnNetwork(conf) || !disabled {
		return nil, nil, fmt.Errorf("gateway %s: NAD %s/%s must use kube-ovn with disableIPAM", g.Name, ns, name)
	}
	if g.Spec.Replicas == 2 || g.Status.HA != nil {
		nextHop, _ := util.SplitStringIP(sub.Spec.Gateway)
		addr, err := netip.ParseAddr(nextHop)
		if err != nil || !addr.Is4() || !addr.IsGlobalUnicast() {
			return nil, nil, fmt.Errorf("gateway %s: external subnet %s requires an IPv4 next hop", g.Name, sub.Name)
		}
	}
	i, err := c.natHAInventory(g.Name)
	if err != nil {
		return nil, nil, err
	}
	return i.Mapping(g)
}

func (c *Controller) haMemberPod(g *ovn.VpcNatGateway, ordinal int) (*core.Pod, error) {
	p, err := c.podsLister.Pods(c.natGwNamespace(g)).Get(fmt.Sprintf("%s-%d", util.GenNatGwName(g.Name), ordinal))
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	return p, err
}

func (c *Controller) haMember(g *ovn.VpcNatGateway, p *core.Pod, provider string) ovn.NatGatewayMember {
	var m ovn.NatGatewayMember
	token := util.NatGatewayMemberInstance(g.Name, p)
	if token == "" {
		return m
	}
	ip, _ := util.SplitStringIP(p.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, provider)])
	addr, err := netip.ParseAddr(ip)
	if err != nil || !addr.Is4() {
		return m
	}
	return ovn.NatGatewayMember{Instance: token, Node: p.Spec.NodeName, LanIP: ip}
}

func (c *Controller) patchNatHA(g *ovn.VpcNatGateway, status *ovn.NatGatewayHAStatus) error {
	if g.Status.HA == status || (status != nil && g.Status.HA != nil && *status == *g.Status.HA) {
		return nil
	}
	body, err := json.Marshal(map[string]any{"metadata": map[string]string{"resourceVersion": g.ResourceVersion}, "status": map[string]any{"ha": status}})
	if err != nil {
		return err
	}
	_, err = c.config.KubeOvnClient.KubeovnV1().VpcNatGateways().Patch(context.Background(), g.Name, types.MergePatchType, body, metav1.PatchOptions{}, "status")
	return err
}

func (c *Controller) haPublicArgs(g *ovn.VpcNatGateway, p *core.Pod, index int) ([]string, error) {
	ifaces, err := c.natGatewayInterfaces(g, p)
	if err != nil {
		return nil, err
	}
	sub, err := c.subnetsLister.Get(util.GetNatGwExternalNetwork(g.Spec.ExternalSubnets))
	if err != nil {
		return nil, err
	}
	mac, probe, err := util.NatGatewayHAExternal(g)
	if err != nil {
		return nil, err
	}
	nextHop, _ := util.SplitStringIP(sub.Spec.Gateway)
	return append(ifaces, strconv.Itoa(index), nextHop, mac, probe), nil
}

func (c *Controller) programHAPublic(g *ovn.VpcNatGateway, p *core.Pod, m ovn.NatGatewayMember, rule []string) ovn.NatGatewayMember {
	m.Veth = util.NatGatewayGuardIndex(p, time.Now())
	if m.Veth == 0 {
		return ovn.NatGatewayMember{}
	}
	args, err := c.haPublicArgs(g, p, m.Veth)
	if err == nil {
		err = c.execNatGwRules(p, "ha-public-set", append(args, rule...))
	}
	if err != nil {
		klog.Errorf("HA gateway %s EIP %s Pod %s/%s veth %d public return check failed: %v", g.Name, rule[1], p.Namespace, p.Name, m.Veth, err)
		return ovn.NatGatewayMember{}
	}
	return m
}

func (c *Controller) restoreHAPrimary(g *ovn.VpcNatGateway, p *core.Pod, h *ovn.NatGatewayHAStatus) error {
	ifaces, err := c.natGatewayInterfaces(g, p)
	if err != nil {
		return err
	}
	sub, err := c.subnetsLister.Get(util.GetNatGwExternalNetwork(g.Spec.ExternalSubnets))
	if err != nil {
		return err
	}
	cidr, _ := util.SplitStringIP(sub.Spec.CIDRBlock)
	prefix, err := netip.ParsePrefix(cidr)
	if err != nil || !prefix.Addr().Is4() {
		return fmt.Errorf("gateway %s subnet %s: cannot restore EIP %s with CIDR %q", g.Name, sub.Name, h.IP, cidr)
	}
	nextHop, _ := util.SplitStringIP(sub.Spec.Gateway)
	var address string
	if h.IP != "" {
		address = fmt.Sprintf("%s/%d", h.IP, prefix.Bits())
	}
	return c.execNatGwRulesInPods([]*core.Pod{p}, "ha-public-restore", append(ifaces, address, nextHop))
}

func haRouteToken(g *ovn.VpcNatGateway, h *ovn.NatGatewayHAStatus) string {
	return fmt.Sprintf("%s/%d/%s/%s/%s/%d", g.UID, g.Generation, h.EIPUID, h.Mapping, h.Secondary.Instance, h.Secondary.Veth)
}

func haSpeakerServing(g *ovn.VpcNatGateway, p *core.Pod, h *ovn.NatGatewayHAStatus, m ovn.NatGatewayMember) bool {
	return m.Instance != "" && util.NatGatewayMemberInstance(g.Name, p) == m.Instance &&
		(m.Veth == 0 || util.NatGatewayGuardIndex(p, time.Now()) == m.Veth) &&
		p.Annotations[util.NatGatewayServingAck] == util.NatGatewayServingToken(g, p, h)
}

// reconcileNatHAMembers runs before any scale-down. Keep the secondary selected
// if the primary cannot serve the current mapping, even when replicas already says one.
func (c *Controller) reconcileNatHAMembers(g *ovn.VpcNatGateway, old *apps.StatefulSet) (bool, error) {
	if g.Spec.Replicas != 2 && g.Status.HA == nil {
		return true, nil
	}
	// Retrying is also necessary for changes in the actual nft rules/default route without a CR event.
	c.addOrUpdateVpcNatGatewayQueue.AddAfter(g.Name, 15*time.Second)
	e, rule, validationErr := c.haMapping(g)
	h := &ovn.NatGatewayHAStatus{Routed: (old == nil && g.Spec.Replicas == 2) || (g.Status.HA != nil && g.Status.HA.Routed)}
	if validationErr != nil {
		h.Reason = validationErr.Error()
		klog.Errorf("reconcile HA gateway %s: %v", g.Name, validationErr)
	}
	if e != nil && e.DeletionTimestamp == nil && e.UID != "" && e.Status.IP != "" && e.Status.IP == e.Spec.V4ip {
		h.EIP = e.Name
		h.EIPUID = string(e.UID)
		h.IP = e.Spec.V4ip
		h.Mapping = strings.Join(rule, ",")
	} else {
		rule = nil
	}
	provider, err := c.GetSubnetProvider(g.Spec.Subnet)
	if err != nil {
		return false, err
	}
	if provider == "" {
		provider = util.OvnProvider
	}
	p, err := c.haMemberPod(g, 0)
	if err != nil {
		return false, err
	}
	q, err := c.haMemberPod(g, 1)
	if err != nil {
		return false, err
	}
	if haPrimaryNeedsInit(g, p) {
		c.initVpcNatGatewayQueue.Add(g.Name)
	}
	// Never publish a replacement rule using a credential from the previous
	// mapping. Drop the old mirror table before allowing the primary writer to switch.
	if oldHA := g.Status.HA; oldHA != nil && oldHA.Mapping != "" && (oldHA.Mapping != h.Mapping || oldHA.EIPUID != h.EIPUID) {
		if p != nil && p.Status.Phase == core.PodRunning && p.DeletionTimestamp == nil {
			if err := c.execNatGwRulesInPods([]*core.Pod{p}, "stateless-mirror-set", nil); err != nil {
				return false, err
			}
		}
		if q != nil && q.Status.Phase == core.PodRunning && q.DeletionTimestamp == nil {
			ifaces, err := c.natGatewayInterfaces(g, q)
			if err != nil {
				return false, err
			}
			if err := c.execNatGwRulesInPods([]*core.Pod{q}, "ha-public-clear", append(ifaces, oldHA.IP)); err != nil {
				return false, err
			}
		}
		h.Mapping = ""
		h.Reason = "ChangingMapping"
		return false, c.patchNatHA(g, h)
	}
	if prev := g.Status.HA; prev != nil && prev.EIPUID == h.EIPUID && prev.Mapping == h.Mapping {
		h.MappingProgrammed = prev.MappingProgrammed
	}
	if len(rule) > 0 {
		m := c.haMember(g, p, provider)
		op, args := "stateless-primary-check", rule
		if rule[0] == "dnat" {
			op, args = "ha-primary-dnat-set", rule[1:]
			if h.Routed {
				op = "ha-primary-dnat-check"
			}
		}
		if m.Instance != "" && p.Annotations[util.VpcNatGatewayInitAnnotation] == "true" && c.execNatGwRulesInPods([]*core.Pod{p}, op, args) == nil {
			h.MappingProgrammed = true
			if h.Routed {
				m = c.programHAPublic(g, p, m, rule)
			}
			h.Primary = m
		}
	}
	shrinking := g.Spec.Replicas != 2
	primaryServing := haSpeakerServing(g, p, h, h.Primary)
	var vpc *ovn.Vpc
	primaryReturn := false
	if len(rule) > 0 {
		vpc, err = c.vpcsLister.Get(g.Spec.Vpc)
		if err != nil {
			return false, err
		}
		if primaryServing {
			primaryReturn, err = c.haReturnReady(vpc, h.EIP, h.Primary, p)
			if err != nil {
				return false, err
			}
		}
	}
	h.Draining = shrinking && (len(rule) == 0 || primaryReturn) && validationErr == nil
	if h.Draining {
		h.DrainID = g.ResourceVersion
		if prev := g.Status.HA; prev != nil && prev.Draining && prev.EIPUID == h.EIPUID && prev.Mapping == h.Mapping && prev.Primary == h.Primary {
			h.DrainID = prev.DrainID
		}
	}
	if q != nil && util.NatGatewayMemberInstance(g.Name, q) != "" {
		m := c.haMember(g, q, provider)
		switch {
		case h.Draining: // Leave the old table in place until both planes acknowledge withdrawal.
		case len(rule) == 0 || !h.MappingProgrammed || m.Instance == "" || (p != nil && p.Spec.NodeName == q.Spec.NodeName):
			if err := c.execNatGwRulesInPods([]*core.Pod{q}, "stateless-mirror-set", nil); err != nil {
				return false, err
			}
		default:
			h.Secondary = c.programHAPublic(g, q, m, rule)
		}
	}
	secondaryServing := haSpeakerServing(g, q, h, h.Secondary)
	secondaryReturn := false
	if secondaryServing && vpc != nil {
		secondaryReturn, err = c.haReturnReady(vpc, h.EIP, h.Secondary, q)
		if err != nil {
			return false, err
		}
	}
	if !shrinking && secondaryReturn {
		h.RouteID = haRouteToken(g, h)
	}
	routeConfirmed := h.RouteID != "" && g.Annotations[util.NatGatewayHARoutedEIP] == h.RouteID
	if !h.Routed && routeConfirmed {
		// Allow the primary guard to be installed only once the other node is
		// forwarding and the network operator has checked the upstream FIB.
		h.Routed = true
	}

	if h.Reason == "" {
		needsReplacement := secondaryReturn && p != nil && p.DeletionTimestamp == nil && !hasGatewayBFDPeer(p, natGatewayBFDPeer(vpc))
		switch {
		case h.Draining:
			h.Reason = "Draining"
		case len(rule) == 0:
			h.Reason = "WaitingForExclusiveMapping"
		case !shrinking && secondaryReturn && (!h.Routed || (needsReplacement && !routeConfirmed)):
			h.Reason = "WaitingForUpstreamRoute"
		case routeConfirmed && needsReplacement && h.Primary.Instance != "":
			h.Reason = "WaitingForPrimaryBFDReplacement"
		case !primaryReturn || !secondaryReturn || h.Primary.Veth == 0:
			h.Reason = "Degraded"
		default:
			h.Reason = "Ready"
		}
	}
	if g.Status.HA == nil || *g.Status.HA != *h {
		if err := c.patchNatHA(g, h); err != nil {
			return false, err
		}
		return !shrinking && validationErr == nil, nil
	}
	if validationErr != nil || !shrinking {
		return validationErr == nil, nil
	}
	if !h.Draining {
		return false, nil
	}
	if q == nil && (old == nil || old.Spec.Replicas == nil || *old.Spec.Replicas == 1) {
		if p != nil && p.Status.Phase == core.PodRunning {
			if h.Routed {
				if err := c.restoreHAPrimary(g, p, h); err != nil {
					return false, err
				}
			} else if err := c.execNatGwRulesInPods([]*core.Pod{p}, "stateless-mirror-set", nil); err != nil {
				return false, err
			}
		}
		return true, c.patchNatHA(g, nil)
	}
	if q != nil {
		if h.IP != "" && q.Spec.NodeName != "" && q.Annotations[util.NatGatewayDrainAck] != util.NatGatewayDrainToken(g, q) {
			return false, nil
		}
		m := c.haMember(g, q, provider)
		lan, _ := util.SplitStringIP(q.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, provider)])
		if lan != "" {
			rows, err := c.OVNNbClient.ListLogicalRouterPolicies(g.Spec.Vpc, -1, nil, true)
			if err != nil {
				return false, err
			}
			for _, r := range rows {
				if slices.Contains(r.Nexthops, lan) || (r.Nexthop != nil && *r.Nexthop == lan) {
					return false, nil
				}
			}
		}
		if h.Routed && h.IP != "" && q.Spec.NodeName != "" && g.Annotations[util.NatGatewayHADrainConfirmed] != h.DrainID {
			return false, nil
		}
		if m.Instance != "" {
			if err := c.execNatGwRulesInPods([]*core.Pod{q}, "stateless-mirror-set", nil); err != nil {
				return false, err
			}
		}
	}
	return true, nil
}

func (c *Controller) statelessReturnHops(v *ovn.Vpc, name string, sessions map[string]string) ([]string, error) {
	e, err := c.iptablesEipsLister.Get(name)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	g, err := c.vpcNatGatewayLister.Get(e.Spec.NatGwDp)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if g.Spec.Vpc != v.Name || g.DeletionTimestamp != nil || e.DeletionTimestamp != nil {
		return nil, nil
	}
	h := g.Status.HA
	if h == nil {
		if g.Spec.Replicas == 2 || g.Spec.DataplaneMode != util.NatDataplaneModeStatelessNft || !e.Status.Ready {
			return nil, nil
		}
		p, err := c.haMemberPod(g, 0)
		if err != nil {
			return nil, err
		}
		if util.NatGatewayMemberInstance(g.Name, p) == "" {
			return nil, nil
		}
		_, rule, err := c.haMapping(g)
		if err != nil {
			klog.Errorf("resolve VPC %s EIP %s single gateway %s: %v", v.Name, name, g.Name, err)
			return nil, nil
		}
		if len(rule) == 0 {
			return nil, nil
		}
		op, args := "stateless-primary-check", rule
		if rule[0] == "dnat" {
			op, args = "ha-primary-dnat-check", rule[1:]
		}
		if err := c.execNatGwRulesInPods([]*core.Pod{p}, op, args); err != nil {
			return nil, nil
		}
		return []string{g.Spec.LanIP}, nil
	}
	if h.EIPUID != string(e.UID) || h.IP != e.Spec.V4ip || h.Mapping == "" {
		return nil, nil
	}
	var hops []string
	for index, m := range []ovn.NatGatewayMember{h.Primary, h.Secondary} {
		if m.Instance == "" || (index == 1 && m.Veth == 0) {
			continue
		}
		p, err := c.haMemberPod(g, index)
		if err != nil {
			return nil, err
		}
		if !haSpeakerServing(g, p, h, m) {
			continue
		}
		hop, err := c.bfdGatewayHop(v, g, p, m.LanIP, sessions)
		if err != nil {
			return nil, err
		}
		if hop != "" {
			hops = append(hops, hop)
		}
	}
	return hops, nil
}

func natHAEventRef(obj any) (gateway, eip string) {
	switch o := obj.(type) {
	case *core.Pod:
		return o.Labels[util.VpcNatGatewayNameLabel], ""
	case *ovn.VpcNatGateway:
		return o.Name, ""
	case *ovn.IptablesEIP:
		return o.Spec.NatGwDp, ""
	case *ovn.IptablesFIPRule:
		return "", o.Spec.EIP
	case *ovn.IptablesDnatRule:
		return "", o.Spec.EIP
	case *ovn.IptablesSnatRule:
		return "", o.Spec.EIP
	}
	return "", ""
}

func (c *Controller) natHAEventGateway(gateway, eip string) string {
	if eip != "" {
		if e, err := c.iptablesEipsLister.Get(eip); err == nil {
			return e.Spec.NatGwDp
		}
	}
	return gateway
}

func (c *Controller) enqueueNATHA(obj any) {
	if t, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = t.Obj
	}
	if g, ok := obj.(*ovn.VpcNatGateway); ok && (g.Status.HA != nil || g.Spec.Replicas == 2) {
		// The gateway may already be absent from the lister on deletion.
		c.addOrUpdateVpcQueue.Add(g.Spec.Vpc)
	}
	c.enqueueUpdateNATHA(nil, obj)
}

func (c *Controller) enqueueUpdateNATHA(oldObj, newObj any) {
	oldGateway, oldEIP := natHAEventRef(oldObj)
	gateway, eip := natHAEventRef(newObj)
	name := c.natHAEventGateway(gateway, eip)
	if oldGateway != gateway || oldEIP != eip {
		if prev := c.natHAEventGateway(oldGateway, oldEIP); prev != name {
			c.enqueueNATHAGateway(prev)
		}
	}
	c.enqueueNATHAGateway(name)
}

func (c *Controller) enqueueNATHAGateway(name string) {
	if name == "" {
		return
	}
	g, err := c.vpcNatGatewayLister.Get(name)
	if err != nil {
		return
	}
	if g.Spec.Replicas == 2 || g.Status.HA != nil {
		c.enqueueAddOrUpdateVpcNatGwByName(name, "HA member change")
		c.addOrUpdateVpcQueue.Add(g.Spec.Vpc)
	} else if v, err := c.vpcsLister.Get(g.Spec.Vpc); err == nil && hasStatelessEIPPolicy(v) {
		// After scale-down, a statelessEIP policy can still track the primary.
		c.addOrUpdateVpcQueue.Add(v.Name)
	}
}

const (
	natHAPrimaryProvider = "ovn.kubernetes.io/nat_gateway_primary_provider"
	natHAPrimaryIP       = "ovn.kubernetes.io/nat_gateway_primary_ip"
)

// prepareNatHAPodAddressRequest checks the current attachments before allocating
// addresses and restores the primary LAN request omitted from the shared template.
func (c *Controller) prepareNatHAPodAddressRequest(pod *core.Pod, networks []*kubeovnNet) (*core.Pod, error) {
	gwName := natGwNameFromStatefulSetOwner(pod)
	if gwName == "" || pod.Annotations[util.VpcNatGatewayAnnotation] != gwName {
		return pod, nil
	}
	gw, err := c.vpcNatGatewayLister.Get(gwName)
	if err != nil {
		return nil, fmt.Errorf("pod %s/%s: get NAT gateway %s: %w", pod.Namespace, pod.Name, gwName, err)
	}
	if pod.Namespace != c.natGwNamespace(gw) {
		return pod, nil
	}

	ha := gw.Spec.Replicas == 2 || gw.Status.HA != nil
	wanSubnet := util.GetNatGwExternalNetwork(gw.Spec.ExternalSubnets)
	request := pod
	for _, network := range networks {
		switch network.Subnet.Name {
		case wanSubnet:
			if ha && !network.DisableIPAM {
				return nil, fmt.Errorf("pod %s/%s gateway %s: WAN provider %s requires disableIPAM", pod.Namespace, pod.Name, gwName, network.ProviderName)
			}
		case gw.Spec.Subnet:
			if ha && network.DisableIPAM {
				return nil, fmt.Errorf("pod %s/%s gateway %s: LAN provider %s requires IPAM", pod.Namespace, pod.Name, gwName, network.ProviderName)
			}
			// A Pod recreated from an old HA template may still need this request after scale-down.
			if lanIP := pod.Annotations[natHAPrimaryIP]; lanIP != "" && pod.Name == util.GenNatGwPodName(gwName) && network.ProviderName == pod.Annotations[natHAPrimaryProvider] {
				request = pod.DeepCopy()
				request.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, network.ProviderName)] = lanIP
			}
		}
	}
	return request, nil
}

func configureHAStatefulSet(sts *apps.StatefulSet, g *ovn.VpcNatGateway, provider string) {
	sts.Spec.Replicas = &g.Spec.Replicas
	sts.Spec.UpdateStrategy = apps.StatefulSetUpdateStrategy{Type: apps.OnDeleteStatefulSetStrategyType}
	if provider == "" {
		provider = util.OvnProvider
	}
	a := sts.Spec.Template.Annotations
	delete(a, fmt.Sprintf(util.IPAddressAnnotationTemplate, provider))
	a[natHAPrimaryProvider] = provider
	a[natHAPrimaryIP] = g.Spec.LanIP
	af := g.Spec.Affinity.DeepCopy()
	if af.PodAntiAffinity == nil {
		af.PodAntiAffinity = &core.PodAntiAffinity{}
	}
	af.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution = append(af.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution, core.PodAffinityTerm{TopologyKey: core.LabelHostname, LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{util.VpcNatGatewayNameLabel: g.Name}}})
	sts.Spec.Template.Spec.Affinity = af
}

func (c *Controller) checkHARule(eipName, gwName string) error {
	if c.vpcNatGatewayLister == nil {
		return nil
	}
	if eipName != "" {
		e, err := c.iptablesEipsLister.Get(eipName)
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		gwName = e.Spec.NatGwDp
	}
	if gwName == "" {
		return nil
	}
	g, err := c.vpcNatGatewayLister.Get(gwName)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if g.Spec.Replicas != 2 && g.Status.HA == nil {
		return nil
	}
	e, rule, err := c.haMapping(g)
	if err == nil && g.Status.HA != nil && g.Status.HA.Mapping != "" && (e == nil || g.Status.HA.EIPUID != string(e.UID) || g.Status.HA.Mapping != strings.Join(rule, ",")) {
		return fmt.Errorf("gateway %s: waiting for old HA mapping to drain", g.Name)
	}
	return err
}

const natHAInitializedInstance = "ovn.kubernetes.io/nat_gateway_init_instance"

func haPrimaryNeedsInit(g *ovn.VpcNatGateway, p *core.Pod) bool {
	if (g.Spec.Replicas != 2 && g.Status.HA == nil) || p == nil {
		return false
	}
	token := util.NatGatewayInstance(p)
	if token == "" {
		return false
	}
	if previous := p.Annotations[natHAInitializedInstance]; previous != "" {
		return previous != token
	}
	return needRestartNatGatewayPod(p)
}

func (c *Controller) natGatewayReplayToken(gwName string) (string, error) {
	if c.vpcNatGatewayLister != nil {
		g, err := c.vpcNatGatewayLister.Get(gwName)
		if err != nil && !apierrors.IsNotFound(err) {
			return "", err
		}
		if g != nil && (g.Spec.Replicas == 2 || g.Status.HA != nil) {
			p, err := c.haMemberPod(g, 0)
			if err != nil {
				return "", err
			}
			if p == nil || util.NatGatewayInstance(p) == "" {
				return "", fmt.Errorf("gateway %s: waiting for primary container", gwName)
			}
			return util.NatGatewayInstance(p), nil
		}
	}
	if err := c.initCreateAt(gwName); err != nil {
		return "", err
	}
	return natGwCreatedAT, nil
}
