package controller

import (
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/cache"

	ovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

type natGatewayInventory struct {
	EIPs  []*ovnv1.IptablesEIP
	FIPs  []*ovnv1.IptablesFIPRule
	DNATs []*ovnv1.IptablesDnatRule
	SNATs []*ovnv1.IptablesSnatRule
}

// validateNATGatewayHAExternalSubnet checks the external underlay required for routed EIPs.
func validateNATGatewayHAExternalSubnet(gateway string, subnet *ovnv1.Subnet) error {
	if subnet.Spec.Vlan == "" || !strings.HasSuffix(subnet.Spec.Provider, ".ovn") || subnet.Annotations[util.NadMacvlanMasterAnnotation] != "" {
		return fmt.Errorf("gateway %s: external subnet %s must use an OVN VLAN without macvlan", gateway, subnet.Name)
	}
	return nil
}

func validateNATGatewayHA(g *ovnv1.VpcNatGateway) error {
	if g.Spec.Replicas < 0 || g.Spec.Replicas > 2 {
		return fmt.Errorf("gateway %s: replicas must be 1 or 2", g.Name)
	}
	if g.Spec.Replicas != 2 {
		return nil
	}
	if g.Spec.DataplaneMode != util.NatDataplaneModeStatelessNft || !g.Spec.NoDefaultEIP || g.Spec.BgpSpeaker.Enabled || g.Spec.QoSPolicy != "" || len(g.Spec.ExternalSubnets) > 1 {
		return fmt.Errorf("gateway %s: two replicas require stateless-nft, noDefaultEIP, one external network, node BGP and no QoS", g.Name)
	}
	_, _, err := util.NatGatewayHAExternal(g)
	return err
}

func (i *natGatewayInventory) Mapping(g *ovnv1.VpcNatGateway) (*ovnv1.IptablesEIP, []string, error) {
	if err := validateNATGatewayHA(g); err != nil {
		return nil, nil, err
	}
	var e *ovnv1.IptablesEIP
	for _, v := range i.EIPs {
		if v.Spec.NatGwDp != g.Name {
			continue
		}
		if e != nil || v.Spec.V6ip != "" || v.Spec.QoSPolicy != "" || util.GetExternalNetwork(v.Spec.ExternalSubnet) != util.GetNatGwExternalNetwork(g.Spec.ExternalSubnets) || v.Annotations[util.BgpAnnotation] != "true" {
			return nil, nil, fmt.Errorf("gateway %s: only one IPv4 EIP with node BGP, matching external subnet and no QoS is supported (EIP %s)", g.Name, v.Name)
		}
		e = v
	}
	for _, d := range i.DNATs {
		if d.Spec.ClusterIP != "" && (d.Labels[util.VpcNatGatewayNameLabel] == g.Name || d.Status.NatGwDp == g.Name) {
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

const natHAReferenceIndex = "natHAReference"

func natHAReferences(obj any) ([]string, error) {
	gateway, eip := natHAEventRef(obj)
	var keys []string
	if gateway != "" {
		keys = append(keys, "gateway/"+gateway)
	}
	if eip != "" {
		keys = append(keys, "eip/"+eip)
	}
	switch r := obj.(type) {
	case *ovnv1.IptablesDnatRule:
		if r.Spec.ClusterIP != "" {
			for _, g := range []string{r.Labels[util.VpcNatGatewayNameLabel], r.Status.NatGwDp} {
				if g != "" {
					keys = append(keys, "gateway/"+g)
				}
			}
		}
	case *ovnv1.IptablesSnatRule:
		if r.Status.NatGwDp != "" {
			keys = append(keys, "gateway/"+r.Status.NatGwDp)
		}
	}
	return keys, nil
}

func registerNatHAIndexes(informers ...cache.SharedIndexInformer) ([]cache.Indexer, error) {
	var stores []cache.Indexer
	for _, inf := range informers {
		if err := inf.AddIndexers(cache.Indexers{natHAReferenceIndex: natHAReferences}); err != nil {
			return nil, err
		}
		stores = append(stores, inf.GetIndexer())
	}
	return stores, nil
}

func (c *Controller) natHAInventory(gateway string) (*natGatewayInventory, error) {
	// The EIP store is first. Its matches determine which rule references to look up.
	var i natGatewayInventory
	refs := []string{"gateway/" + gateway}
	for _, store := range c.natHAStores {
		seen := sets.New[any]()
		for _, ref := range refs {
			objects, err := store.ByIndex(natHAReferenceIndex, ref)
			if err != nil {
				return nil, err
			}
			for _, obj := range objects {
				if seen.Has(obj) {
					continue
				}
				seen.Insert(obj)
				switch r := obj.(type) {
				case *ovnv1.IptablesEIP:
					i.EIPs = append(i.EIPs, r)
					refs = append(refs, "eip/"+r.Name)
				case *ovnv1.IptablesFIPRule:
					i.FIPs = append(i.FIPs, r)
				case *ovnv1.IptablesDnatRule:
					i.DNATs = append(i.DNATs, r)
				case *ovnv1.IptablesSnatRule:
					i.SNATs = append(i.SNATs, r)
				}
			}
		}
	}
	return &i, nil
}
