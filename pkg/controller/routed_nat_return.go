package controller

import (
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/klog/v2"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

const (
	routedReturnPriority = 26990
	routedReturnOwner    = "routed-nat-return"
)

type routedReturnPath struct {
	gateway string
	hops    []string
}

// Reconcile by VPC so that policies with a deleted gateway or mapping also disappear.
func (c *Controller) reconcileRoutedReturnPaths() {
	vpcs, err := c.vpcsLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("list VPCs for routed NAT return policies: %v", err)
		return
	}
	gateways, err := c.vpcNatGatewayLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("list gateways for routed NAT return policies: %v", err)
		return
	}
	for _, vpc := range vpcs {
		if vpc.DeletionTimestamp != nil {
			continue
		}
		if err := c.syncRoutedReturnPaths(vpc, gateways); err != nil {
			klog.Errorf("sync routed NAT return policies for VPC %s: %v", vpc.Name, err)
		}
	}
}

func (c *Controller) syncRoutedReturnPaths(vpc *kubeovnv1.Vpc, gateways []*kubeovnv1.VpcNatGateway) error {
	desired := map[string]routedReturnPath{}
	for _, gw := range gateways {
		if gw.Spec.Vpc != vpc.Name || gw.DeletionTimestamp != nil || gw.Spec.Replicas < 2 || gw.Annotations[util.NatGwRoutedNADAnnotation] == "" || gw.Spec.DataplaneMode != util.NatDataplaneModeStatelessNft {
			continue
		}
		pods, err := c.listNatGwPods(gw)
		if err != nil {
			return err
		}
		matches, err := c.gatewayReturnMatches(gw)
		if err != nil {
			return err
		}
		for match, vip := range matches {
			var eligible []*corev1.Pod
			for _, p := range pods {
				if !util.RoutedVIPHealthy(p, vip) {
					continue
				}
				node, err := c.nodesLister.Get(p.Spec.NodeName)
				if err == nil && nodeReady(node) {
					eligible = append(eligible, p)
				}
			}
			hops, err := natGwVipRouteNextHops(gw, eligible)
			if err != nil {
				return err
			}
			if len(hops) == 0 {
				continue
			}
			if old, ok := desired[match]; ok && old.gateway != gw.Name {
				return fmt.Errorf("ambiguous backend route %s on gateways %s and %s", match, old.gateway, gw.Name)
			}
			desired[match] = routedReturnPath{gateway: gw.Name, hops: hops}
		}
	}
	existing, err := c.OVNNbClient.ListLogicalRouterPolicies(vpc.Name, routedReturnPriority, nil, true)
	if err != nil {
		return err
	}
	for _, policy := range existing {
		path, wanted := desired[policy.Match]
		if policy.ExternalIDs[routedReturnOwner] != "true" {
			delete(desired, policy.Match)
			continue
		}
		if !wanted {
			if err := c.OVNNbClient.DeleteLogicalRouterPolicyByUUID(vpc.Name, policy.UUID); err != nil {
				return err
			}
			continue
		}
		current := slices.Clone(policy.Nexthops)
		slices.Sort(current)
		if !slices.Equal(current, path.hops) || policy.Action != "reroute" {
			policy.Action = "reroute"
			policy.Nexthops = path.hops
			if err := c.OVNNbClient.UpdateLogicalRouterPolicy(policy, &policy.Action, &policy.Nexthops); err != nil {
				return err
			}
		}
		delete(desired, policy.Match)
	}
	for match, path := range desired {
		if err := c.addPolicyRouteToVpc(vpc.Name, &kubeovnv1.PolicyRoute{Priority: routedReturnPriority, Match: match, Action: kubeovnv1.PolicyRouteActionReroute, NextHopIP: strings.Join(path.hops, ",")}, map[string]string{ovs.ExternalIDVendor: util.CniTypeName, routedReturnOwner: "true", ovs.ExternalIDVpcNatGateway: path.gateway}); err != nil {
			return err
		}
	}
	return nil
}

func (c *Controller) gatewayReturnMatches(gw *kubeovnv1.VpcNatGateway) (map[string]string, error) {
	selector := labels.SelectorFromSet(labels.Set{util.VpcNatGatewayNameLabel: gw.Name})
	fips, err := c.iptablesFipsLister.List(selector)
	if err != nil {
		return nil, err
	}
	dnats, err := c.iptablesDnatRulesLister.List(selector)
	if err != nil {
		return nil, err
	}
	// Subnet destination allow policies have higher priority. Also retain normal service and join routing.
	var guards []string
	for _, cidrs := range []string{c.config.ServiceClusterIPRange, c.config.NodeSwitchCIDR, c.config.DefaultCIDR} {
		v4, _ := util.SplitStringIP(cidrs)
		if v4 != "" {
			guards = append(guards, "ip4.dst != "+v4)
		}
	}
	matches := make(map[string]string, len(fips)+len(dnats))
	for _, f := range fips {
		if f.DeletionTimestamp == nil && f.Status.Ready && f.Status.NatGwDp == gw.Name && f.Status.InternalIP == f.Spec.InternalIP {
			if m := backendReturnMatch(f.Spec.InternalIP, "", "", guards); m != "" {
				matches[m] = f.Status.V4ip
			}
		}
	}
	for _, d := range dnats {
		if d.DeletionTimestamp == nil && d.Status.Ready && d.Status.NatGwDp == gw.Name && d.Spec.EIP != "" && d.Spec.Type != kubeovnv1.DnatRuleTypeShare && d.Status.InternalIP == d.Spec.InternalIP && d.Status.InternalPort == d.Spec.InternalPort && d.Status.Protocol == d.Spec.Protocol {
			if m := backendReturnMatch(d.Spec.InternalIP, d.Spec.Protocol, d.Spec.InternalPort, guards); m != "" {
				matches[m] = d.Status.V4ip
			}
		}
	}
	return matches, nil
}

func backendReturnMatch(host, protocol, port string, guards []string) string {
	ip, err := netip.ParseAddr(host)
	if err != nil || !ip.Is4() {
		return ""
	}
	terms := []string{"ip4.src == " + ip.String()}
	if protocol != "" || port != "" {
		protocol = strings.ToLower(protocol)
		p, err := strconv.ParseUint(port, 10, 16)
		if err != nil || p == 0 || (protocol != "tcp" && protocol != "udp") {
			return ""
		}
		terms = append(terms, fmt.Sprintf("%s.src == %d", protocol, p))
	}
	return strings.Join(append(terms, guards...), " && ")
}
