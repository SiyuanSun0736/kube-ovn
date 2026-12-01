package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ovn "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestHAStatefulSetDoesNotSharePrimaryLAN(t *testing.T) {
	g := &ovn.VpcNatGateway{ObjectMeta: metav1.ObjectMeta{Name: "public"}, Spec: ovn.VpcNatGatewaySpec{Replicas: 2, LanIP: "10.0.0.2"}}
	s := &apps.StatefulSet{}
	s.Spec.Template.Annotations = map[string]string{util.IPAddressAnnotation: "10.0.0.2"}
	configureHAStatefulSet(s, g, "")
	require.EqualValues(t, 2, *s.Spec.Replicas)
	require.NotContains(t, s.Spec.Template.Annotations, util.IPAddressAnnotation)
	require.Equal(t, "10.0.0.2", s.Spec.Template.Annotations[natHAPrimaryIP])
	require.Equal(t, apps.OnDeleteStatefulSetStrategyType, s.Spec.UpdateStrategy.Type)
	require.Nil(t, g.Spec.Affinity.PodAntiAffinity)
	terms := s.Spec.Template.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	require.Len(t, terms, 1)
	require.Equal(t, core.LabelHostname, terms[0].TopologyKey)
	require.Equal(t, "public", terms[0].LabelSelector.MatchLabels[util.VpcNatGatewayNameLabel])
}

func TestHAGatewayAllocatesOnlyLANAddresses(t *testing.T) {
	const wanProvider = "wan.default.ovn"
	g := &ovn.VpcNatGateway{ObjectMeta: metav1.ObjectMeta{Name: "public"}, Spec: ovn.VpcNatGatewaySpec{
		Namespace: "default", Replicas: 2, LanIP: "10.0.0.10", Subnet: "lan", ExternalSubnets: []string{"wan"}, NoDefaultEIP: true,
	}}
	lan := &ovn.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "lan"}, Spec: ovn.SubnetSpec{
		Provider: util.OvnProvider, Protocol: ovn.ProtocolIPv4, CIDRBlock: "10.0.0.0/24", Gateway: "10.0.0.1", Vpc: "tenant", ExcludeIps: []string{"10.0.0.1"},
	}}
	wan := &ovn.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "wan"}, Spec: ovn.SubnetSpec{
		Provider: wanProvider, Protocol: ovn.ProtocolIPv4, CIDRBlock: "192.0.2.0/24", Gateway: "192.0.2.1", Vlan: "public", EnableDHCP: true,
	}}
	vlan := &ovn.Vlan{ObjectMeta: metav1.ObjectMeta{Name: wan.Spec.Vlan}, Spec: ovn.VlanSpec{Provider: "provider-a"}}
	nad := &nadv1.NetworkAttachmentDefinition{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "wan"}, Spec: nadv1.NetworkAttachmentDefinitionSpec{
		Config: `{"type":"kube-ovn","disableIPAM":true}`,
	}}
	sts := &apps.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: util.GenNatGwName(g.Name)}}
	annotations, err := util.GenNatGwPodAnnotations(nil, g, nad.Namespace, nad.Name, util.OvnProvider, "")
	require.NoError(t, err)
	sts.Spec.Template.Annotations = annotations
	configureHAStatefulSet(sts, g, util.OvnProvider)
	owner := metav1.NewControllerRef(sts, apps.SchemeGroupVersion.WithKind("StatefulSet"))
	pods := make([]*core.Pod, 0, 2)
	for ordinal := range 2 {
		pods = append(pods, &core.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("%s-%d", sts.Name, ordinal), Namespace: nad.Namespace,
			Annotations: sts.Spec.Template.DeepCopy().Annotations, OwnerReferences: []metav1.OwnerReference{*owner},
		}})
	}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*ovn.Subnet{lan, wan}, Vlans: []*ovn.Vlan{vlan}, NetworkAttachments: []*nadv1.NetworkAttachmentDefinition{nad}, Pods: pods,
		Vpcs: []*ovn.Vpc{{ObjectMeta: metav1.ObjectMeta{Name: lan.Spec.Vpc}, Status: ovn.VpcStatus{TunnelKey: 1234}}}, VpcNatGateways: []*ovn.VpcNatGateway{g},
	})
	require.NoError(t, err)
	c := fc.fakeController
	c.initVpcNatGatewayQueue = newTypedRateLimitingQueue[string]("InitVpcNatGateway", nil)
	t.Cleanup(c.initVpcNatGatewayQueue.ShutDown)
	// An accidental WAN allocation fails because only the LAN subnet is in IPAM.
	c.ipam = newIPAMForTest([]*ovn.Subnet{lan})
	for ordinal, pod := range pods {
		nets, err := c.getPodKubeovnNets(pod)
		require.NoError(t, err)
		require.Len(t, nets, 2)
		require.True(t, nets[0].DisableIPAM)
		require.False(t, nets[1].DisableIPAM)
		// Reject changes to either attachment before creating ports or reserving addresses.
		nets[0].DisableIPAM = false
		_, err = c.reconcileAllocateSubnets(pod, nets)
		require.ErrorContains(t, err, "WAN provider "+wanProvider+" requires disableIPAM")
		nets[0].DisableIPAM = true
		nets[1].DisableIPAM = true
		_, err = c.reconcileAllocateSubnets(pod, nets)
		require.ErrorContains(t, err, "LAN provider "+util.OvnProvider+" requires IPAM")
		nets[1].DisableIPAM = false

		fc.mockOvnClient.EXPECT().CreateLogicalSwitchPort(
			wan.Name, ovs.PodNameToPortName(pod.Name, pod.Namespace, wanProvider), "", gomock.Any(), pod.Name, pod.Namespace,
			false, "", "", false, gomock.Any(), "",
		).Return(nil)
		fc.mockOvnClient.EXPECT().CreateLogicalSwitchPort(
			lan.Name, ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider), gomock.Any(), gomock.Any(), pod.Name, pod.Namespace,
			false, "", "", false, gomock.Any(), lan.Spec.Vpc,
		).Return(nil)
		allocated, err := c.reconcileAllocateSubnets(pod, nets)
		require.NoError(t, err)
		require.NotContains(t, pod.Annotations, util.IPAddressAnnotation)
		lanIP := allocated.Annotations[util.IPAddressAnnotation]
		if ordinal == 0 {
			require.Equal(t, g.Spec.LanIP, lanIP)
		} else {
			require.NotEmpty(t, lanIP)
			require.NotEqual(t, g.Spec.LanIP, lanIP)
		}
		require.Equal(t, "true", allocated.Annotations[fmt.Sprintf(util.AllocatedAnnotationTemplate, wanProvider)])
		require.NotEmpty(t, allocated.Annotations[fmt.Sprintf(util.MacAddressAnnotationTemplate, wanProvider)])
		require.NotContains(t, allocated.Annotations, fmt.Sprintf(util.IPAddressAnnotationTemplate, wanProvider))
	}
	ips, err := c.config.KubeOvnClient.KubeovnV1().IPs().List(context.Background(), metav1.ListOptions{})
	require.NoError(t, err)
	require.Len(t, ips.Items, 2)
	for _, address := range ips.Items {
		require.Equal(t, lan.Name, address.Spec.Subnet)
	}

	t.Run("scale-down", func(t *testing.T) {
		gw := g.DeepCopy()
		gw.Spec.Replicas = 1
		gw.Status.HA = &ovn.NatGatewayHAStatus{Draining: true}
		store := fc.fakeInformers.vpcNatGwInformer.Informer().GetStore()
		require.NoError(t, store.Update(gw))

		pod := pods[0]
		nets, err := c.getPodKubeovnNets(pod)
		require.NoError(t, err)
		nets[0].DisableIPAM = false
		_, err = c.prepareNatHAPodAddressRequest(pod, nets)
		require.ErrorContains(t, err, "WAN provider "+wanProvider+" requires disableIPAM")

		gw = gw.DeepCopy()
		gw.Status.HA = nil
		require.NoError(t, store.Update(gw))
		request, err := c.prepareNatHAPodAddressRequest(pod, nets)
		require.NoError(t, err)
		require.Equal(t, g.Spec.LanIP, request.Annotations[util.IPAddressAnnotation])
	})
}

func TestHAStatefulSetRequiresBFD(t *testing.T) {
	const peer = "10.0.0.254"
	g := &ovn.VpcNatGateway{ObjectMeta: metav1.ObjectMeta{Name: "public"}, Spec: ovn.VpcNatGatewaySpec{
		Namespace: "default", Vpc: "tenant", Subnet: "lan", LanIP: "10.0.0.2", ExternalSubnets: []string{"wan"}, NoDefaultEIP: true,
	}}
	lan := &ovn.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "lan"}, Spec: ovn.SubnetSpec{Provider: util.OvnProvider, Gateway: "10.0.0.1"}}
	wan := &ovn.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "wan"}, Spec: ovn.SubnetSpec{Provider: "wan.default.ovn"}}
	for _, tc := range []struct {
		name     string
		replicas int32
		ready    bool
	}{
		{"single replica", 1, false},
		{"two replicas wait for BFD port", 2, false},
		{"two replicas enable BFD", 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gw := g.DeepCopy()
			gw.Spec.Replicas = tc.replicas
			vpc := &ovn.Vpc{ObjectMeta: metav1.ObjectMeta{Name: gw.Spec.Vpc}, Spec: ovn.VpcSpec{BFDPort: &ovn.BFDPort{Enabled: true, IP: peer}}}
			if tc.ready {
				vpc.Status.BFDPort = ovn.BFDPortStatus{Name: "bfd@tenant", IP: peer}
			}
			fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*ovn.Subnet{lan, wan}, Vpcs: []*ovn.Vpc{vpc}})
			require.NoError(t, err)
			sts, err := fc.fakeController.genNatGwStatefulSet(gw, nil, 0)
			if tc.replicas == 2 && !tc.ready {
				require.ErrorContains(t, err, "requires a ready IPv4 VPC bfdPort")
				return
			}
			require.NoError(t, err)
			idx := slices.IndexFunc(sts.Spec.Template.Spec.Containers, func(c core.Container) bool { return c.Name == "bfdd" })
			if tc.replicas == 1 {
				require.Equal(t, -1, idx)
				return
			}
			require.NotEqual(t, -1, idx)
			require.Contains(t, sts.Spec.Template.Spec.Containers[idx].Env, core.EnvVar{Name: "BFD_PEER_IPS", Value: peer})
			require.Contains(t, sts.Spec.Template.Annotations[fmt.Sprintf(util.RoutesAnnotationTemplate, util.OvnProvider)], peer+"/32")
		})
	}
}

func TestHAExpansionRequiresWANWithoutIPAM(t *testing.T) {
	g := &ovn.VpcNatGateway{ObjectMeta: metav1.ObjectMeta{Name: "public"}, Spec: ovn.VpcNatGatewaySpec{
		Replicas: 2, Namespace: "default", Subnet: "lan", ExternalSubnets: []string{"wan"}, NoDefaultEIP: true,
	}}
	lan := &ovn.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "lan"}, Spec: ovn.SubnetSpec{Provider: util.OvnProvider}}
	wan := &ovn.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "wan"}, Spec: ovn.SubnetSpec{Provider: "wan.default.ovn", Vlan: "public"}}
	nad := &nadv1.NetworkAttachmentDefinition{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "wan"}, Spec: nadv1.NetworkAttachmentDefinitionSpec{
		Config: `{"type":"kube-ovn"}`,
	}}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		Subnets: []*ovn.Subnet{lan, wan}, NetworkAttachments: []*nadv1.NetworkAttachmentDefinition{nad}, VpcNatGateways: []*ovn.VpcNatGateway{g},
	})
	require.NoError(t, err)
	c := fc.fakeController
	c.addOrUpdateVpcNatGatewayQueue = newTypedRateLimitingQueue[string]("VpcNatGateway", nil)
	t.Cleanup(c.addOrUpdateVpcNatGatewayQueue.ShutDown)
	old := &apps.StatefulSet{}
	canUpdate, err := c.reconcileNatHAMembers(g, old)
	require.NoError(t, err)
	require.False(t, canUpdate)
	updated, err := c.config.KubeOvnClient.KubeovnV1().VpcNatGateways().Get(context.Background(), g.Name, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotNil(t, updated.Status.HA)
	require.Contains(t, updated.Status.HA.Reason, "NAD default/wan must use kube-ovn with disableIPAM")
}

func TestHAPrimaryWriterNeverUsesSecondary(t *testing.T) {
	p := runningNatGwPod("gw")
	q := p.DeepCopy()
	q.Name = util.GenNatGwName("gw") + "-1"
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Pods: []*core.Pod{q}})
	require.NoError(t, err)
	_, err = fc.fakeController.getNatGwPod("gw", p.Namespace)
	require.Error(t, err)
}

func TestHAStatusPatchClearsOldCredentials(t *testing.T) {
	g := &ovn.VpcNatGatewayStatus{HA: &ovn.NatGatewayHAStatus{Mapping: "old", Secondary: ovn.NatGatewayMember{Instance: "stale"}}}
	b, err := g.Bytes()
	require.NoError(t, err)
	require.NotContains(t, string(b), `"ha"`)
	require.Equal(t, "stale", g.HA.Secondary.Instance)
	require.NotSame(t, g.HA, g.DeepCopy().HA)
}

func TestHAStatelessPolicySurvivesPrimaryLoss(t *testing.T) {
	g := fakeGw("ha")
	g.Spec.Vpc = "tenant"
	g.Spec.Replicas = 2
	q := runningNatGwPod(g.Name)
	q.Name = util.GenNatGwName(g.Name) + "-1"
	q.UID = "pod-b"
	q.Spec.NodeName = "node-b"
	q.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(&apps.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: util.GenNatGwName(g.Name)}}, apps.SchemeGroupVersion.WithKind("StatefulSet"))}
	q.Status.Conditions = []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}
	q.Status.ContainerStatuses = []core.ContainerStatus{{Name: vpcNatGwContainerName, ContainerID: "containerd://instance-b", State: core.ContainerState{Running: &core.ContainerStateRunning{}}}}
	e := &ovn.IptablesEIP{ObjectMeta: metav1.ObjectMeta{Name: "public", UID: "eip-uid"}, Spec: ovn.IptablesEIPSpec{NatGwDp: g.Name, V4ip: "192.0.2.1"}}
	g.Status.HA = &ovn.NatGatewayHAStatus{EIP: e.Name, EIPUID: string(e.UID), IP: e.Spec.V4ip, Mapping: "fip,192.0.2.1,10.0.0.8", Primary: ovn.NatGatewayMember{Instance: "missing", LanIP: "10.0.0.2"}, Secondary: ovn.NatGatewayMember{Instance: util.NatGatewayInstance(q), LanIP: "10.0.0.3", Node: q.Spec.NodeName, Veth: 72}}
	q.Annotations = map[string]string{
		util.NatGatewayServingAck: util.NatGatewayServingToken(g, q, g.Status.HA),
		util.NatGatewayHAARPGuard: fmt.Sprintf("%s|72|%d", util.NatGatewayInstance(q), time.Now().Unix()),
	}
	const peer = "10.0.0.254"
	q.Spec.Containers = []core.Container{vpcEgressGatewayContainerBFDD("test", peer, 1000, 1000, 3)}
	v := &ovn.Vpc{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant"},
		Spec: ovn.VpcSpec{
			BFDPort:      &ovn.BFDPort{Enabled: true, IP: peer},
			PolicyRoutes: []*ovn.PolicyRoute{{Priority: 21100, Match: "ip4.src == 10.0.0.8", Action: ovn.PolicyRouteActionReroute, StatelessEIP: e.Name}},
		},
		Status: ovn.VpcStatus{BFDPort: ovn.BFDPortStatus{Name: "bfd@tenant", IP: peer}},
	}
	for _, tc := range []struct {
		name    string
		restart bool
		noTC    bool
		noGuard bool
		noBFD   bool
		oldPeer bool
		noPort  bool
	}{
		{name: "only secondary"},
		{name: "secondary restarted before replay", restart: true},
		{name: "TC not ready", noTC: true},
		{name: "ARP guard not ready", noGuard: true},
		{name: "BFD sidecar missing", noBFD: true},
		{name: "BFD sidecar still uses the old peer", oldPeer: true},
		{name: "VPC BFD port unavailable", noPort: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod := q.DeepCopy()
			vpc := v.DeepCopy()
			if tc.restart {
				pod.Status.ContainerStatuses[0].ContainerID = "containerd://new"
			}
			if tc.noTC {
				delete(pod.Annotations, util.NatGatewayServingAck)
			}
			if tc.noGuard {
				delete(pod.Annotations, util.NatGatewayHAARPGuard)
			}
			if tc.noBFD {
				pod.Spec.Containers = nil
			}
			if tc.oldPeer {
				vpc.Spec.BFDPort.IP = "10.0.0.253"
				vpc.Status.BFDPort.IP = vpc.Spec.BFDPort.IP
			}
			if tc.noPort {
				vpc.Status.BFDPort = ovn.BFDPortStatus{}
			}
			fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{VpcNatGateways: []*ovn.VpcNatGateway{g}, IptablesEIPs: []*ovn.IptablesEIP{e}, Pods: []*core.Pod{pod}})
			require.NoError(t, err)
			wantDrop := tc.restart || tc.noTC || tc.noGuard || tc.noBFD || tc.oldPeer || tc.noPort
			owner := map[string]string{natHABFDOwner: vpc.Name}
			if !wantDrop {
				fc.mockOvnClient.EXPECT().CreateBFD(vpc.Status.BFDPort.Name, "10.0.0.3", 1000, 1000, 3, owner).
					Return(&ovnnb.BFD{UUID: "bfd-b", ExternalIDs: owner}, nil)
			}
			sessions := map[string]string{}
			routes, err := fc.fakeController.resolveStatelessPolicies(vpc, sessions)
			require.NoError(t, err)
			require.Empty(t, vpc.Spec.PolicyRoutes[0].NextHopIP)
			if wantDrop {
				require.Equal(t, ovn.PolicyRouteActionDrop, routes[0].Action)
				require.Empty(t, routes[0].NextHopIP)
				require.Empty(t, sessions)
			} else {
				require.Equal(t, ovn.PolicyRouteActionReroute, routes[0].Action)
				require.Equal(t, "10.0.0.3", routes[0].NextHopIP)
				require.Equal(t, []string{"bfd-b"}, statelessPolicySessions(routes[0], sessions))
			}
		})
	}
}

func TestHAStatelessPolicyUpdatesBFDReferences(t *testing.T) {
	fc, err := newFakeControllerWithOptions(t, nil)
	require.NoError(t, err)
	c := fc.fakeController
	const vpc = "tenant"
	owner := map[string]string{natHABFDOwner: vpc}
	sessions := map[string]string{"10.0.0.2": "bfd-a", "10.0.0.3": "bfd-b"}
	original := &ovnnb.LogicalRouterPolicy{
		UUID: "policy-id", Priority: 21100, Match: "ip4.src == 10.0.0.8",
		Action: "drop", ExternalIDs: map[string]string{"vendor": "kube-ovn"},
	}
	existing := []*ovnnb.LogicalRouterPolicy{original}
	desired := &ovn.PolicyRoute{Priority: original.Priority, Match: original.Match, StatelessEIP: "public"}
	for _, step := range []struct {
		action ovn.PolicyRouteAction
		hops   []string
		ids    []string
	}{
		{ovn.PolicyRouteActionReroute, []string{"10.0.0.2", "10.0.0.3"}, []string{"bfd-a", "bfd-b"}},
		{ovn.PolicyRouteActionReroute, []string{"10.0.0.3"}, []string{"bfd-b"}},
		{ovn.PolicyRouteActionDrop, nil, nil},
	} {
		desired.Action = step.action
		desired.NextHopIP = strings.Join(step.hops, ",")
		want := *original
		want.Action = string(step.action)
		want.Nexthops = step.hops
		want.BFDSessions = step.ids
		if len(step.ids) > 0 {
			want.ExternalIDs = map[string]string{"vendor": "kube-ovn", natHABFDOwner: vpc}
		}
		fc.mockOvnClient.EXPECT().UpdateLogicalRouterPolicy(&want, &want.Action, &want.Nexthops, &want.Nexthop, &want.BFDSessions, &want.ExternalIDs).Return(nil)
		require.NoError(t, c.updateStatelessPolicyMembers(vpc, existing, []*ovn.PolicyRoute{desired}, sessions))
		require.Equal(t, &want, existing[0])
		require.NoError(t, c.updateStatelessPolicyMembers(vpc, existing, []*ovn.PolicyRoute{desired}, sessions))
	}

	fc.mockOvnClient.EXPECT().FindBFD(owner).Return([]ovnnb.BFD{
		{UUID: "bfd-a", DstIP: "10.0.0.2"},
		{UUID: "bfd-b", DstIP: "10.0.0.3"},
	}, nil)
	fc.mockOvnClient.EXPECT().DeleteBFD("bfd-a").Return(nil)
	require.NoError(t, c.pruneNatHABFD(vpc, map[string]string{"10.0.0.3": "bfd-b"}))
}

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
				ObjectMeta: metav1.ObjectMeta{Name: "wan", Annotations: map[string]string{util.NadMacvlanMasterAnnotation: tc.macvlan}},
				Spec:       ovn.SubnetSpec{Vlan: tc.vlan, Provider: tc.provider},
			}
			err := validateNATGatewayHAExternalSubnet("gw", subnet)
			if tc.valid {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, "gateway gw: external subnet wan")
		})
	}
}

func TestNATGatewayHAInventory(t *testing.T) {
	g := &ovn.VpcNatGateway{ObjectMeta: metav1.ObjectMeta{Name: "gw", Annotations: map[string]string{util.NatGatewayHANeighborMAC: "02:12:34:56:78:90", util.NatGatewayHAProbeIP: "198.51.100.1"}}, Spec: ovn.VpcNatGatewaySpec{Replicas: 2, DataplaneMode: util.NatDataplaneModeStatelessNft, NoDefaultEIP: true, ExternalSubnets: []string{"wan"}}}
	e := &ovn.IptablesEIP{ObjectMeta: metav1.ObjectMeta{Name: "public", Annotations: map[string]string{util.BgpAnnotation: "true"}}, Spec: ovn.IptablesEIPSpec{NatGwDp: "gw", ExternalSubnet: "wan", V4ip: "198.51.100.3"}}
	i := natGatewayInventory{EIPs: []*ovn.IptablesEIP{e}, DNATs: []*ovn.IptablesDnatRule{{Spec: ovn.IptablesDnatRuleSpec{EIP: "public", InternalIP: "10.0.0.3", ExternalPort: "53", InternalPort: "8053", Protocol: "UDP"}}}}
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

func TestHARouteConfirmationIdentity(t *testing.T) {
	g := fakeGw("ha")
	g.Generation = 1
	h := &ovn.NatGatewayHAStatus{EIPUID: "eip", IP: "192.0.2.1", Mapping: "fip,192.0.2.1,10.0.0.8", Secondary: ovn.NatGatewayMember{Instance: "pod/container", Veth: 72}}
	token := haRouteToken(g, h)
	require.NotEqual(t, h.IP, token)
	g.ResourceVersion = "new-status-version"
	require.Equal(t, token, haRouteToken(g, h))
	g.Generation += 2
	require.NotEqual(t, token, haRouteToken(g, h))
	g.Generation -= 2
	for _, change := range []func(*ovn.NatGatewayHAStatus){func(h *ovn.NatGatewayHAStatus) { h.EIPUID = "replacement" }, func(h *ovn.NatGatewayHAStatus) { h.Secondary.Instance = "rescheduled/container" }, func(h *ovn.NatGatewayHAStatus) { h.Secondary.Veth++ }, func(h *ovn.NatGatewayHAStatus) { h.Mapping = "new" }} {
		modified := *h
		change(&modified)
		require.NotEqual(t, token, haRouteToken(g, &modified))
	}
}

func TestHAReturnReady(t *testing.T) {
	const peer = "10.0.0.254"
	member := ovn.NatGatewayMember{LanIP: "10.0.0.3"}
	owner := map[string]string{natHABFDOwner: "tenant"}
	for _, tc := range []struct {
		name                   string
		sidecar, up, installed bool
		want                   bool
	}{
		{"old primary", false, true, true, false}, {"BFD down", true, false, true, false}, {"policy missing session", true, true, false, false}, {"ready", true, true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{})
			require.NoError(t, err)
			vpc := &ovn.Vpc{ObjectMeta: metav1.ObjectMeta{Name: "tenant"}, Spec: ovn.VpcSpec{BFDPort: &ovn.BFDPort{Enabled: true, IP: peer}, PolicyRoutes: []*ovn.PolicyRoute{{StatelessEIP: "e", Priority: 100, Match: "ip4"}}}, Status: ovn.VpcStatus{BFDPort: ovn.BFDPortStatus{Name: "bfd", IP: peer}}}
			pod := &core.Pod{}
			if tc.sidecar {
				pod.Spec.Containers = []core.Container{vpcEgressGatewayContainerBFDD("test", peer, 1000, 1000, 3)}
				status := ovnnb.BFDStatusDown
				if tc.up {
					status = ovnnb.BFDStatusUp
				}
				fc.mockOvnClient.EXPECT().ListBFDs("bfd", member.LanIP).Return([]ovnnb.BFD{{UUID: "bfd-id", ExternalIDs: owner, Status: &status}}, nil)
				if tc.up {
					policy := &ovnnb.LogicalRouterPolicy{Priority: 100, Match: "ip4", Action: "reroute", Nexthops: []string{member.LanIP}}
					if tc.installed {
						policy.BFDSessions = []string{"bfd-id"}
					}
					fc.mockOvnClient.EXPECT().ListLogicalRouterPolicies("tenant", -1, owner, false).Return([]*ovnnb.LogicalRouterPolicy{policy}, nil)
				}
			}
			ready, err := fc.fakeController.haReturnReady(vpc, "e", member, pod)
			require.NoError(t, err)
			require.Equal(t, tc.want, ready)
		})
	}
}

func TestHAInventorySelectsGatewayAndEIP(t *testing.T) {
	d := &ovn.IptablesDnatRule{ObjectMeta: metav1.ObjectMeta{Name: "svc", Labels: map[string]string{util.VpcNatGatewayNameLabel: "a"}}, Spec: ovn.IptablesDnatRuleSpec{EIP: "e", ClusterIP: "10.0.0.3"}}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{
		IptablesEIPs: []*ovn.IptablesEIP{
			{ObjectMeta: metav1.ObjectMeta{Name: "e"}, Spec: ovn.IptablesEIPSpec{NatGwDp: "a"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "other"}, Spec: ovn.IptablesEIPSpec{NatGwDp: "b"}},
		},
		IptablesDnatRules: []*ovn.IptablesDnatRule{d},
		IptablesSnatRules: []*ovn.IptablesSnatRule{{ObjectMeta: metav1.ObjectMeta{Name: "old"}, Status: ovn.IptablesSnatRuleStatus{NatGwDp: "a"}}},
		IptablesFIPs:      []*ovn.IptablesFIPRule{{ObjectMeta: metav1.ObjectMeta{Name: "other"}, Spec: ovn.IptablesFIPRuleSpec{EIP: "other"}}},
	})
	require.NoError(t, err)
	inv, err := fc.fakeController.natHAInventory("a")
	require.NoError(t, err)
	require.Len(t, inv.EIPs, 1)
	require.Len(t, inv.SNATs, 1)
	require.Len(t, inv.DNATs, 1)
	require.Empty(t, inv.FIPs)
}
