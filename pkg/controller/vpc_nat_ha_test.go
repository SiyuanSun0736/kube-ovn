package controller

import (
	"context"
	"fmt"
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
		Replicas: 2, LanIP: "10.0.0.10", Subnet: "lan", ExternalSubnets: []string{"wan"}, NoDefaultEIP: true,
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
	v := &ovn.Vpc{ObjectMeta: metav1.ObjectMeta{Name: "tenant"}, Spec: ovn.VpcSpec{PolicyRoutes: []*ovn.PolicyRoute{{Priority: 21100, Match: "ip4.src == 10.0.0.8", Action: ovn.PolicyRouteActionReroute, StatelessEIP: e.Name}}}}
	for _, tc := range []struct {
		name    string
		restart bool
		noTC    bool
		noGuard bool
	}{{"only secondary", false, false, false}, {"secondary restarted before replay", true, false, false}, {"TC not ready", false, true, false}, {"ARP guard not ready", false, false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			pod := q.DeepCopy()
			if tc.restart {
				pod.Status.ContainerStatuses[0].ContainerID = "containerd://new"
			}
			if tc.noTC {
				delete(pod.Annotations, util.NatGatewayServingAck)
			}
			if tc.noGuard {
				delete(pod.Annotations, util.NatGatewayHAARPGuard)
			}
			fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{VpcNatGateways: []*ovn.VpcNatGateway{g}, IptablesEIPs: []*ovn.IptablesEIP{e}, Pods: []*core.Pod{pod}})
			require.NoError(t, err)
			routes, err := fc.fakeController.resolveStatelessPolicies(v, map[string]string{})
			require.NoError(t, err)
			require.Empty(t, v.Spec.PolicyRoutes[0].NextHopIP)
			if tc.restart || tc.noTC || tc.noGuard {
				require.Equal(t, ovn.PolicyRouteActionDrop, routes[0].Action)
				require.Empty(t, routes[0].NextHopIP)
			} else {
				require.Equal(t, ovn.PolicyRouteActionReroute, routes[0].Action)
				require.Equal(t, "10.0.0.3", routes[0].NextHopIP)
			}
		})
	}
}
