package util

import (
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"

	ovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
)

// NATGatewayInventory is evaluated by both admission (including the proposed object)
// and reconciliation. Multiple concurrent admissions must never enable a partial EIP.
type NATGatewayInventory struct {
	EIPs  []*ovnv1.IptablesEIP
	FIPs  []*ovnv1.IptablesFIPRule
	DNATs []*ovnv1.IptablesDnatRule
	SNATs []*ovnv1.IptablesSnatRule
}

func ValidateNATGatewayHA(g *ovnv1.VpcNatGateway) error {
	if g.Spec.Replicas < 0 || g.Spec.Replicas > 2 {
		return fmt.Errorf("gateway %s: replicas must be 1 or 2", g.Name)
	}
	if g.Spec.Replicas != 2 {
		return nil
	}
	if g.Spec.DataplaneMode != NatDataplaneModeStatelessNft || !g.Spec.NoDefaultEIP || g.Spec.BgpSpeaker.Enabled || g.Spec.QoSPolicy != "" || len(g.Spec.ExternalSubnets) > 1 {
		return fmt.Errorf("gateway %s: two replicas require stateless-nft, noDefaultEIP, one external network, node BGP and no QoS", g.Name)
	}
	return nil
}

func (i *NATGatewayInventory) Mapping(g *ovnv1.VpcNatGateway) (*ovnv1.IptablesEIP, []string, error) {
	if err := ValidateNATGatewayHA(g); err != nil {
		return nil, nil, err
	}
	var e *ovnv1.IptablesEIP
	for _, v := range i.EIPs {
		if v.Spec.NatGwDp != g.Name {
			continue
		}
		if e != nil || v.Spec.V6ip != "" || v.Spec.QoSPolicy != "" || GetExternalNetwork(v.Spec.ExternalSubnet) != GetNatGwExternalNetwork(g.Spec.ExternalSubnets) || v.Annotations[BgpAnnotation] != "true" {
			return nil, nil, fmt.Errorf("gateway %s: only one IPv4 EIP with node BGP, matching external subnet and no QoS is supported (EIP %s)", g.Name, v.Name)
		}
		e = v
	}
	for _, d := range i.DNATs {
		if d.Spec.ClusterIP != "" && (d.Labels[VpcNatGatewayNameLabel] == g.Name || d.Status.NatGwDp == g.Name) {
			return nil, nil, fmt.Errorf("gateway %s: ClusterIP DNAT %s not supported", g.Name, d.Name)
		}
	}
	if e == nil {
		return nil, nil, nil
	}
	for _, s := range i.SNATs {
		if s.Spec.EIP == e.Name || s.Status.NatGwDp == g.Name {
			return nil, nil, fmt.Errorf("gateway %s EIP %s: SNAT %s incompatible with two replicas", g.Name, e.Name, s.Name)
		}
	}
	var rule []string
	for _, f := range i.FIPs {
		if f.Spec.EIP != e.Name {
			continue
		}
		addr, err := netip.ParseAddr(f.Spec.InternalIP)
		if rule != nil || err != nil || !addr.Is4() {
			return nil, nil, fmt.Errorf("gateway %s EIP %s: FIP %s requires one exclusive IPv4 mapping", g.Name, e.Name, f.Name)
		}
		rule = []string{"fip", e.Spec.V4ip, addr.String()}
		if f.DeletionTimestamp != nil {
			rule = []string{}
		}
	}
	for _, d := range i.DNATs {
		if d.Spec.EIP != e.Name {
			continue
		}
		proto := strings.ToLower(d.Spec.Protocol)
		addr, err := netip.ParseAddr(d.Spec.InternalIP)
		ext, x := strconv.ParseUint(d.Spec.ExternalPort, 10, 16)
		in, y := strconv.ParseUint(d.Spec.InternalPort, 10, 16)
		if rule != nil || d.Spec.ClusterIP != "" || d.Spec.SessionAffinity != "" || (d.Spec.Type != "" && d.Spec.Type != ovnv1.DnatRuleTypeExclusive) || err != nil || !addr.Is4() || (proto != "tcp" && proto != "udp") || x != nil || y != nil || ext == 0 || in == 0 {
			return nil, nil, fmt.Errorf("gateway %s EIP %s: DNAT %s requires one exclusive IPv4 TCP/UDP mapping", g.Name, e.Name, d.Name)
		}
		rule = []string{"dnat", e.Spec.V4ip, addr.String(), proto, strconv.FormatUint(ext, 10), strconv.FormatUint(in, 10)}
		if d.DeletionTimestamp != nil {
			rule = []string{}
		}
	}
	if e.DeletionTimestamp != nil {
		return e, nil, nil
	}
	return e, rule, nil
}

func NatGatewayDrainToken(g *ovnv1.VpcNatGateway, p *corev1.Pod) string {
	return fmt.Sprintf("%s/%d/%s/%s/%s", g.UID, g.Generation, p.UID, g.Status.HA.EIPUID, g.Status.HA.DrainID)
}
