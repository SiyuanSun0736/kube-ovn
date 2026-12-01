package util

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ovn "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
)

func TestValidateNATGatewayHAExternalSubnet(t *testing.T) {
	for _, tc := range []struct {
		name     string
		vlan     string
		provider string
		macvlan  string
		valid    bool
	}{
		{name: "OVN VLAN", vlan: "public", provider: "wan.default.ovn", valid: true},
		{name: "no VLAN", provider: "wan.default.ovn"},
		{name: "non-OVN attachment", vlan: "public", provider: "wan.default"},
		{name: "macvlan", vlan: "public", provider: "wan.default.ovn", macvlan: "eth1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			subnet := &ovn.Subnet{
				ObjectMeta: metav1.ObjectMeta{Name: "wan", Annotations: map[string]string{NadMacvlanMasterAnnotation: tc.macvlan}},
				Spec:       ovn.SubnetSpec{Vlan: tc.vlan, Provider: tc.provider},
			}
			err := ValidateNATGatewayHAExternalSubnet("gw", subnet)
			if tc.valid {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, "gateway gw: external subnet wan")
		})
	}
}

func TestNATGatewayHAInventory(t *testing.T) {
	g := &ovn.VpcNatGateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Annotations: map[string]string{NatGatewayHANeighborMAC: "02:12:34:56:78:90", NatGatewayHAProbeIP: "198.51.100.1"}}, Spec: ovn.VpcNatGatewaySpec{Replicas: 2, DataplaneMode: NatDataplaneModeStatelessNft, NoDefaultEIP: true, ExternalSubnets: []string{"wan"}}}
	e := &ovn.IptablesEIP{ObjectMeta: metav1.ObjectMeta{Name: "public", Annotations: map[string]string{BgpAnnotation: "true"}}, Spec: ovn.IptablesEIPSpec{NatGwDp: "gw", ExternalSubnet: "wan", V4ip: "198.51.100.3"}}
	i := NATGatewayInventory{EIPs: []*ovn.IptablesEIP{e}, DNATs: []*ovn.IptablesDnatRule{{Spec: ovn.IptablesDnatRuleSpec{EIP: "public", InternalIP: "10.0.0.3", ExternalPort: "53", InternalPort: "8053", Protocol: "UDP"}}}}
	_, rule, err := i.Mapping(g)
	require.NoError(t, err)
	require.Equal(t, []string{"dnat", e.Spec.V4ip, "10.0.0.3", "udp", "53", "8053"}, rule)
	i.SNATs = []*ovn.IptablesSnatRule{{Spec: ovn.IptablesSnatRuleSpec{EIP: e.Name, InternalCIDR: "10.0.0.3/32"}}}
	_, _, err = i.Mapping(g)
	require.ErrorContains(t, err, "SNAT")
	i.SNATs = nil
	i.FIPs = []*ovn.IptablesFIPRule{{Spec: ovn.IptablesFIPRuleSpec{EIP: e.Name, InternalIP: "10.0.0.4"}}}
	_, _, err = i.Mapping(g)
	require.Error(t, err)
	i.DNATs = nil
	_, rule, err = i.Mapping(g)
	require.NoError(t, err)
	require.Equal(t, "fip", rule[0])
	e.Spec.QoSPolicy = "limit"
	_, _, err = i.Mapping(g)
	require.Error(t, err)
}

func TestNATGatewayDrainGeneration(t *testing.T) {
	g := &ovn.VpcNatGateway{ObjectMeta: metav1.ObjectMeta{UID: "gw", Generation: 3}, Status: ovn.VpcNatGatewayStatus{HA: &ovn.NatGatewayHAStatus{EIPUID: "id"}}}
	p := &core.Pod{ObjectMeta: metav1.ObjectMeta{UID: "pod"}}
	old := NatGatewayDrainToken(g, p)
	g.Generation += 2
	require.NotEqual(t, old, NatGatewayDrainToken(g, p))
	old = NatGatewayDrainToken(g, p)
	g.Status.HA.DrainID = "retry"
	require.NotEqual(t, old, NatGatewayDrainToken(g, p))
	old = NatGatewayDrainToken(g, p)
	p.UID = "new"
	require.NotEqual(t, old, NatGatewayDrainToken(g, p))
}

func TestNatGatewayGuardIndex(t *testing.T) {
	p := &core.Pod{ObjectMeta: metav1.ObjectMeta{UID: "pod", Annotations: map[string]string{
		NatGatewayHAARPGuard: "pod/containerd://one|72|1000",
	}}, Status: core.PodStatus{ContainerStatuses: []core.ContainerStatus{{
		Name: "vpc-nat-gw", ContainerID: "containerd://one", State: core.ContainerState{Running: &core.ContainerStateRunning{}},
	}}}}
	require.Equal(t, 72, NatGatewayGuardIndex(p, time.Unix(1010, 0)))
	require.Zero(t, NatGatewayGuardIndex(p, time.Unix(1050, 0)))
	p.Status.ContainerStatuses[0].ContainerID = "containerd://two"
	require.Zero(t, NatGatewayGuardIndex(p, time.Unix(1010, 0)))
}
