package controller

import (
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	ovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

// SNAT shards have different public addresses. A return packet therefore reaches
// the gateway holding its connection, not an arbitrary independent conntrack table.
func snatPodReady(p *corev1.Pod) bool {
	if p.DeletionTimestamp != nil || p.Status.Phase != corev1.PodRunning || p.Spec.NodeName == "" || p.Annotations[util.VpcNatGatewayInitAnnotation] != "true" {
		return false
	}
	for _, cond := range p.Status.Conditions {
		if cond.Type == corev1.PodReady {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}

func (c *Controller) usesSNATShard(gwName, ruleName string) bool {
	gw, err := c.vpcNatGatewayLister.Get(gwName)
	if err != nil {
		return false
	}
	vpc, err := c.vpcsLister.Get(gw.Spec.Vpc)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(vpc.Spec.PolicyRoutes, func(r *ovnv1.PolicyRoute) bool { return slices.Contains(r.SNATRules, ruleName) })
}

func (c *Controller) snatShardNeedsReplay(s *ovnv1.IptablesSnatRule, e *ovnv1.IptablesEIP) bool {
	if !c.usesSNATShard(e.Spec.NatGwDp, s.Name) {
		return false
	}
	p, err := c.podsLister.Pods(c.natEipNamespace(e)).Get(util.GenNatGwPodName(e.Spec.NatGwDp))
	if err != nil || !snatPodReady(p) {
		return false
	}
	token := util.NatGatewayInstance(p)
	return token != "" && token != s.Status.AppliedInstance
}

func natGatewayBFDPeer(vpc *ovnv1.Vpc) string {
	if !vpc.Spec.BFDPort.IsEnabled() || vpc.Status.BFDPort.Name == "" || vpc.Status.BFDPort.IP != vpc.Spec.BFDPort.IP {
		return ""
	}
	v4, _ := util.SplitStringIP(vpc.Status.BFDPort.IP)
	addr, err := netip.ParseAddr(strings.SplitN(v4, "/", 2)[0])
	if err != nil || !addr.Is4() {
		return ""
	}
	return addr.String()
}

const snatBFDOwner = "snat-shard-vpc"

func (c *Controller) snatShardHop(vpc *ovnv1.Vpc, name string, sessions map[string]string) (string, error) {
	s, err := c.iptablesSnatRulesLister.Get(name)
	if err != nil {
		return "", err
	}
	cidr, _ := util.SplitStringIP(s.Spec.InternalCIDR)
	if cidr == "" || s.DeletionTimestamp != nil || !s.Status.Ready || s.Status.InternalCIDR != cidr || s.Spec.EIP == "" || s.Status.NatGwDp == "" {
		return "", nil
	}
	e, err := c.iptablesEipsLister.Get(s.Spec.EIP)
	if err != nil {
		return "", err
	}
	if e.DeletionTimestamp != nil || !e.Status.Ready || e.Status.IP == "" || e.Status.IP != s.Status.V4ip || e.Spec.NatGwDp != s.Status.NatGwDp || s.Labels[util.EipUIDLabel] != string(e.UID) {
		return "", nil
	}
	gw, err := c.vpcNatGatewayLister.Get(e.Spec.NatGwDp)
	if err != nil {
		return "", err
	}
	ns := c.natGwNamespace(gw)
	if gw.DeletionTimestamp != nil || gw.Spec.Vpc != vpc.Name || (e.Spec.Namespace != "" && e.Spec.Namespace != ns) {
		return "", nil
	}
	p, err := c.podsLister.Pods(ns).Get(util.GenNatGwPodName(gw.Name))
	if err != nil {
		return "", err
	}
	owner := metav1.GetControllerOf(p)
	if !snatPodReady(p) || owner == nil || owner.APIVersion != "apps/v1" || owner.Kind != util.KindStatefulSet || owner.Name != util.GenNatGwName(gw.Name) {
		return "", nil
	}
	subnet, err := c.subnetsLister.Get(gw.Spec.Subnet)
	if err != nil {
		return "", err
	}
	if subnet.Spec.Vpc != vpc.Name {
		return "", nil
	}
	provider := subnet.Spec.Provider
	if provider == "" {
		provider = util.OvnProvider
	}
	lan, _ := util.SplitStringIP(p.Annotations[fmt.Sprintf(util.IPAddressAnnotationTemplate, provider)])
	ip, err := netip.ParseAddr(lan)
	if err != nil || !ip.Is4() || lan != gw.Spec.LanIP {
		return "", nil
	}
	token := util.NatGatewayInstance(p)
	if token == "" {
		return "", nil
	}
	if s.Status.AppliedInstance != token {
		c.addIptablesSnatRuleQueue.Add(s.Name)
		return "", nil
	}
	return c.bfdGatewayHop(vpc, gw, p, lan, sessions)
}

func (c *Controller) bfdGatewayHop(vpc *ovnv1.Vpc, gw *ovnv1.VpcNatGateway, p *corev1.Pod, lan string, sessions map[string]string) (string, error) {
	if gw.Spec.LanBFD {
		peer := natGatewayBFDPeer(vpc)
		if peer == "" || !slices.ContainsFunc(p.Spec.Containers, func(ct corev1.Container) bool {
			return ct.Name == "bfdd" && slices.ContainsFunc(ct.Env, func(ev corev1.EnvVar) bool { return ev.Name == "BFD_PEER_IPS" && ev.Value == peer })
		}) {
			return "", nil
		}
		if sessions[lan] == "" {
			row, err := c.OVNNbClient.CreateBFD(vpc.Status.BFDPort.Name, lan, 1000, 1000, 3, map[string]string{snatBFDOwner: vpc.Name})
			if err != nil {
				return "", err
			}
			if row.ExternalIDs[snatBFDOwner] != vpc.Name {
				return "", fmt.Errorf("VPC %s gateway %s: BFD session %s for LAN %s already owned by another consumer", vpc.Name, gw.Name, row.UUID, lan)
			}
			sessions[lan] = row.UUID
		}
	}
	return lan, nil
}

func (c *Controller) resolveSNATPolicies(vpc *ovnv1.Vpc, sessions map[string]string) ([]*ovnv1.PolicyRoute, error) {
	routes := slices.Clone(vpc.Spec.PolicyRoutes)
	for i, r := range routes {
		if len(r.SNATRules) == 0 && r.StatelessEIP == "" {
			continue
		}
		hops := make([]string, 0, len(r.SNATRules))
		for _, name := range r.SNATRules {
			hop, err := c.snatShardHop(vpc, name, sessions)
			if err != nil && !apierrors.IsNotFound(err) {
				return nil, fmt.Errorf("priority %d SNAT %s: %w", r.Priority, name, err)
			}
			if hop != "" {
				hops = append(hops, hop)
			}
		}
		if r.StatelessEIP != "" {
			var err error
			hops, err = c.statelessReturnHops(vpc, r.StatelessEIP, sessions)
			if err != nil {
				return nil, err
			}
		}
		slices.Sort(hops)
		resolved := r.DeepCopy()
		resolved.NextHopIP = strings.Join(slices.Compact(hops), ",")
		if len(hops) == 0 {
			resolved.Action = ovnv1.PolicyRouteActionDrop
		}
		routes[i] = resolved
	}
	return routes, nil
}

// Dependency events wake only the owning VPC, and only when it has opted in.
func (c *Controller) enqueueSNATShardVpc(obj any) {
	if tomb, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tomb.Obj
	}
	var gwName, vpcName string
	switch v := obj.(type) {
	case *corev1.Pod:
		gwName = v.Labels[util.VpcNatGatewayNameLabel]
	case *ovnv1.VpcNatGateway:
		vpcName = v.Spec.Vpc
	case *ovnv1.IptablesEIP:
		gwName = v.Spec.NatGwDp
	case *ovnv1.IptablesSnatRule:
		gwName = v.Status.NatGwDp
	default:
		return
	}
	if vpcName == "" {
		if gwName == "" {
			return
		}
		gw, err := c.vpcNatGatewayLister.Get(gwName)
		if err != nil {
			if !apierrors.IsNotFound(err) {
				klog.Errorf("get gateway %s for SNAT shard event: %v", gwName, err)
			}
			return
		}
		vpcName = gw.Spec.Vpc
	}
	v, err := c.vpcsLister.Get(vpcName)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			klog.Errorf("get VPC %s for SNAT shard event: %v", vpcName, err)
		}
		return
	}
	for _, r := range v.Spec.PolicyRoutes {
		if len(r.SNATRules) > 0 || r.StatelessEIP != "" {
			c.addOrUpdateVpcQueue.Add(vpcName)
			return
		}
	}
}

func (c *Controller) updateSNATPolicyMembers(vpc string, existing []*ovnnb.LogicalRouterPolicy, desired []*ovnv1.PolicyRoute, sessions map[string]string) error {
	for _, r := range desired {
		for i := range existing {
			old := existing[i]
			if old.Priority != r.Priority || old.Match != r.Match {
				continue
			}
			if len(r.SNATRules) == 0 && r.StatelessEIP == "" && old.ExternalIDs[snatBFDOwner] == "" {
				continue
			}
			if old.ExternalIDs["vpc-egress-gateway"] != "" || old.ExternalIDs["subnet"] != "" || old.ExternalIDs["isU2ORoutePolicy"] == "true" {
				return fmt.Errorf("VPC %s SNAT policy %d %q conflicts with managed OVN policy %s", vpc, r.Priority, r.Match, old.UUID)
			}
			ids := snatPolicySessions(r, sessions)
			oldIDs := slices.Clone(old.BFDSessions)
			slices.Sort(oldIDs)
			if slices.Equal(ids, oldIDs) && old.Action == string(r.Action) && getLogicalPolicyNextHopKey(old) == normalizePolicyRouteNextHops(r.NextHopIP) {
				continue
			}
			updated := *old
			updated.ExternalIDs = maps.Clone(old.ExternalIDs)
			if len(ids) > 0 {
				if updated.ExternalIDs == nil {
					updated.ExternalIDs = map[string]string{}
				}
				updated.ExternalIDs[snatBFDOwner] = vpc
			} else {
				delete(updated.ExternalIDs, snatBFDOwner)
			}
			updated.BFDSessions = ids
			updated.Action = string(r.Action)
			updated.Nexthop = nil
			updated.Nexthops = nil
			if r.NextHopIP != "" {
				updated.Nexthops = strings.Split(r.NextHopIP, ",")
			}
			if err := c.OVNNbClient.UpdateLogicalRouterPolicy(&updated, &updated.Action, &updated.Nexthops, &updated.Nexthop, &updated.BFDSessions, &updated.ExternalIDs); err != nil {
				return fmt.Errorf("update VPC %s SNAT policy priority %d match %q next hops %q: %w", vpc, r.Priority, r.Match, r.NextHopIP, err)
			}
			existing[i] = &updated // #nosec G602 -- i ranges over existing; the slice is never resized.
		}
	}
	return nil
}

func snatPolicySessions(r *ovnv1.PolicyRoute, sessions map[string]string) []string {
	var ids []string
	if len(r.SNATRules) > 0 || r.StatelessEIP != "" {
		for hop := range strings.SplitSeq(r.NextHopIP, ",") {
			if id := sessions[hop]; id != "" {
				ids = append(ids, id)
			}
		}
	}
	slices.Sort(ids)
	return ids
}

// Delete only our own rows, after the corresponding router policies have been updated.
func (c *Controller) pruneSNATBFD(vpc string, used map[string]string) error {
	rows, err := c.OVNNbClient.FindBFD(map[string]string{snatBFDOwner: vpc})
	if err != nil {
		return err
	}
	for _, row := range rows {
		if used[row.DstIP] != row.UUID {
			if err := c.OVNNbClient.DeleteBFD(row.UUID); err != nil {
				return fmt.Errorf("delete stale VPC %s BFD %s for LAN %s: %w", vpc, row.UUID, row.DstIP, err)
			}
		}
	}
	return nil
}
