package controller

import (
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	ovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func hasVpcBFDPort(vpc *ovnv1.Vpc) bool {
	return vpc.Spec.BFDPort.IsEnabled() || vpc.Status.BFDPort.Name != ""
}

func hasStatelessEIPPolicy(vpc *ovnv1.Vpc) bool {
	return slices.ContainsFunc(vpc.Spec.PolicyRoutes, func(r *ovnv1.PolicyRoute) bool { return r.StatelessEIP != "" })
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

const natHABFDOwner = "natgw-ha-vpc"

func (c *Controller) bfdGatewayHop(vpc *ovnv1.Vpc, gw *ovnv1.VpcNatGateway, p *corev1.Pod, lan string, sessions map[string]string) (string, error) {
	if !hasGatewayBFDPeer(p, natGatewayBFDPeer(vpc)) {
		return "", nil
	}
	if sessions[lan] == "" {
		row, err := c.OVNNbClient.CreateBFD(vpc.Status.BFDPort.Name, lan, 1000, 1000, 3, map[string]string{natHABFDOwner: vpc.Name})
		if err != nil {
			return "", err
		}
		if row.ExternalIDs[natHABFDOwner] != vpc.Name {
			return "", fmt.Errorf("VPC %s gateway %s: BFD session %s for LAN %s already owned by another consumer", vpc.Name, gw.Name, row.UUID, lan)
		}
		sessions[lan] = row.UUID
	}
	return lan, nil
}

func (c *Controller) resolveStatelessPolicies(vpc *ovnv1.Vpc, sessions map[string]string) ([]*ovnv1.PolicyRoute, error) {
	routes := slices.Clone(vpc.Spec.PolicyRoutes)
	for i, r := range routes {
		if r.StatelessEIP == "" {
			continue
		}
		hops, err := c.statelessReturnHops(vpc, r.StatelessEIP, sessions)
		if err != nil {
			return nil, err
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

func (c *Controller) updateStatelessPolicyMembers(vpc string, existing []*ovnnb.LogicalRouterPolicy, desired []*ovnv1.PolicyRoute, sessions map[string]string) error {
	for _, r := range desired {
		for i := range existing {
			old := existing[i]
			if old.Priority != r.Priority || old.Match != r.Match {
				continue
			}
			if r.StatelessEIP == "" && old.ExternalIDs[natHABFDOwner] == "" {
				continue
			}
			if old.ExternalIDs["vpc-egress-gateway"] != "" || old.ExternalIDs["subnet"] != "" || old.ExternalIDs["isU2ORoutePolicy"] == "true" {
				return fmt.Errorf("VPC %s stateless EIP policy %d %q conflicts with managed OVN policy %s", vpc, r.Priority, r.Match, old.UUID)
			}
			ids := statelessPolicySessions(r, sessions)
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
				updated.ExternalIDs[natHABFDOwner] = vpc
			} else {
				delete(updated.ExternalIDs, natHABFDOwner)
			}
			updated.BFDSessions = ids
			updated.Action = string(r.Action)
			updated.Nexthop = nil
			updated.Nexthops = nil
			if r.NextHopIP != "" {
				updated.Nexthops = strings.Split(r.NextHopIP, ",")
			}
			if err := c.OVNNbClient.UpdateLogicalRouterPolicy(&updated, &updated.Action, &updated.Nexthops, &updated.Nexthop, &updated.BFDSessions, &updated.ExternalIDs); err != nil {
				return fmt.Errorf("update VPC %s stateless EIP policy priority %d match %q next hops %q: %w", vpc, r.Priority, r.Match, r.NextHopIP, err)
			}
			existing[i] = &updated // #nosec G602 -- i ranges over existing; the slice is never resized.
		}
	}
	return nil
}

func statelessPolicySessions(r *ovnv1.PolicyRoute, sessions map[string]string) []string {
	var ids []string
	if r.StatelessEIP != "" {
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
func (c *Controller) pruneNatHABFD(vpc string, used map[string]string) error {
	rows, err := c.OVNNbClient.FindBFD(map[string]string{natHABFDOwner: vpc})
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

func hasGatewayBFDPeer(p *corev1.Pod, peer string) bool {
	return peer != "" && p != nil && slices.ContainsFunc(p.Spec.Containers, func(ct corev1.Container) bool {
		return ct.Name == "bfdd" && slices.Contains(ct.Env, corev1.EnvVar{Name: "BFD_PEER_IPS", Value: peer})
	})
}

// A member can carry the return path once every policy for this EIP references its live BFD session.
func (c *Controller) haReturnReady(vpc *ovnv1.Vpc, eip string, member ovnv1.NatGatewayMember, pod *corev1.Pod) (bool, error) {
	if !hasGatewayBFDPeer(pod, natGatewayBFDPeer(vpc)) || member.LanIP == "" {
		return false, nil
	}
	rows, err := c.OVNNbClient.ListBFDs(vpc.Status.BFDPort.Name, member.LanIP)
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		if row.Status == nil || *row.Status != ovnnb.BFDStatusUp || row.ExternalIDs[natHABFDOwner] != vpc.Name {
			continue
		}
		policies, err := c.OVNNbClient.ListLogicalRouterPolicies(vpc.Name, -1, map[string]string{natHABFDOwner: vpc.Name}, false)
		if err != nil {
			return false, err
		}
		found := false
		for _, r := range vpc.Spec.PolicyRoutes {
			if r.StatelessEIP != eip {
				continue
			}
			found = true
			if !slices.ContainsFunc(policies, func(policy *ovnnb.LogicalRouterPolicy) bool {
				return policy.Priority == r.Priority && policy.Match == r.Match && policy.Action == string(ovnv1.PolicyRouteActionReroute) && slices.Contains(policy.Nexthops, member.LanIP) && slices.Contains(policy.BFDSessions, row.UUID)
			}) {
				return false, nil
			}
		}
		return found, nil
	}
	return false, nil
}
