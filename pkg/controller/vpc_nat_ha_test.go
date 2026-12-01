package controller

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ovn "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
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
