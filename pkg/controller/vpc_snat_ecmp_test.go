package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/utils/ptr"

	ovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	listers "github.com/kubeovn/kube-ovn/pkg/client/listers/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/ovnnb"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestSNATShardECMP(t *testing.T) {
	index := func() cache.Indexer {
		return cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	}
	ss, es, gs, ps, ns, vs := index(), index(), index(), index(), index(), index()
	q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
	defer q.ShutDown()
	vq := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())
	defer vq.ShutDown()
	c := &Controller{config: &Configuration{PodNamespace: "system"}, vpcsLister: listers.NewVpcLister(vs), subnetsLister: listers.NewSubnetLister(ns), podsLister: corelisters.NewPodLister(ps), iptablesSnatRulesLister: listers.NewIptablesSnatRuleLister(ss), iptablesEipsLister: listers.NewIptablesEIPLister(es), vpcNatGatewayLister: listers.NewVpcNatGatewayLister(gs), addIptablesSnatRuleQueue: q, addOrUpdateVpcQueue: vq}
	route := &ovnv1.PolicyRoute{Priority: 100, Match: "ip4.src == 10.1.0.0/24", Action: ovnv1.PolicyRouteActionReroute, SNATRules: []string{"b", "a"}}
	v := &ovnv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: "tenant"}, Spec: ovnv1.VpcSpec{PolicyRoutes: []*ovnv1.PolicyRoute{route}}}
	require.NoError(t, vs.Add(v))
	require.NoError(t, ns.Add(&ovnv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "lan"}, Spec: ovnv1.SubnetSpec{Vpc: v.Name, Provider: util.OvnProvider}}))
	var pods []*corev1.Pod
	for i, name := range []string{"a", "b"} {
		lan := []string{"10.0.0.2", "10.0.0.3"}[i]
		public := []string{"192.0.2.2", "192.0.2.3"}[i]
		meta := metav1.ObjectMeta{Name: name, UID: types.UID(name)}
		gw := &ovnv1.VpcNatGateway{ObjectMeta: meta, Spec: ovnv1.VpcNatGatewaySpec{Vpc: v.Name, Subnet: "lan", LanIP: lan}}
		require.NoError(t, gs.Add(gw))
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: util.GenNatGwPodName(name), Namespace: "system", UID: types.UID(name), Labels: util.GenNatGwLabels(name), Annotations: map[string]string{util.VpcNatGatewayInitAnnotation: "true", util.IPAddressAnnotation: lan}, OwnerReferences: []metav1.OwnerReference{{Kind: util.KindStatefulSet, APIVersion: "apps/v1", Name: util.GenNatGwName(name), Controller: ptr.To(true)}}}, Spec: corev1.PodSpec{NodeName: name}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}, ContainerStatuses: []corev1.ContainerStatus{{Name: vpcNatGwContainerName, ContainerID: "runtime://1", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}
		require.NoError(t, ps.Add(p))
		pods = append(pods, p)
		require.NoError(t, es.Add(&ovnv1.IptablesEIP{ObjectMeta: meta, Spec: ovnv1.IptablesEIPSpec{NatGwDp: name}, Status: ovnv1.IptablesEIPStatus{IP: public, Ready: true}}))
		meta.Labels = map[string]string{util.EipUIDLabel: name}
		require.NoError(t, ss.Add(&ovnv1.IptablesSnatRule{ObjectMeta: meta, Spec: ovnv1.IptablesSnatRuleSpec{EIP: name, InternalCIDR: "10.1.0.0/24"}, Status: ovnv1.IptablesSnatRuleStatus{NatGwDp: name, InternalCIDR: "10.1.0.0/24", Ready: true, V4ip: public, AppliedInstance: util.NatGatewayInstance(p)}}))
	}
	check := func(ip string) {
		t.Helper()
		r, err := c.resolveSNATPolicies(v, map[string]string{})
		require.NoError(t, err)
		require.Equal(t, ip, r[0].NextHopIP)
		if ip == "" {
			require.Equal(t, ovnv1.PolicyRouteActionDrop, r[0].Action)
		} else {
			require.Equal(t, ovnv1.PolicyRouteActionReroute, r[0].Action)
		}
		require.Empty(t, route.NextHopIP)
	}
	check("10.0.0.2,10.0.0.3")
	p := pods[0].DeepCopy()
	p.Status.Conditions = nil
	require.NoError(t, ps.Update(p))
	check("10.0.0.3")
	require.NoError(t, ps.Delete(pods[1]))
	check("")
	c.enqueueSNATShardVpc(cache.DeletedFinalStateUnknown{Obj: pods[1]})
	require.Equal(t, 1, vq.Len())
	p = pods[0].DeepCopy()
	p.Status.ContainerStatuses[0].ContainerID = "runtime://replacement"
	require.NoError(t, ps.Update(p))
	check("")
	require.Equal(t, 1, q.Len())
	require.NoError(t, ps.Update(pods[0]))
	check("10.0.0.2")
	other := v.DeepCopy()
	other.Name = "another-tenant"
	r, err := c.resolveSNATPolicies(other, map[string]string{})
	require.NoError(t, err)
	require.Equal(t, ovnv1.PolicyRouteActionDrop, r[0].Action)
}

func TestSNATShardUpdatesOVNRow(t *testing.T) {
	f := newFakeController(t)
	row := &ovnnb.LogicalRouterPolicy{UUID: "same-row", Priority: 21000, Match: "ip4.src == 10.0.0.0/24", Action: "reroute", Nexthops: []string{"10.0.0.2", "10.0.0.3"}}
	rows := []*ovnnb.LogicalRouterPolicy{row}
	desired := []*ovnv1.PolicyRoute{{Priority: row.Priority, Match: row.Match, Action: ovnv1.PolicyRouteActionDrop, SNATRules: []string{"a", "b"}}}
	f.mockOvnClient.EXPECT().UpdateLogicalRouterPolicy(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).Times(1)
	require.NoError(t, f.fakeController.updateSNATPolicyMembers("tenant", rows, desired, nil))
	require.Equal(t, row.UUID, rows[0].UUID)
	require.Equal(t, "drop", rows[0].Action)
	require.Empty(t, rows[0].Nexthops)
	require.Equal(t, "reroute", row.Action)
	// A second reconcile must issue no OVSDB call or delete/add the row.
	require.NoError(t, f.fakeController.updateSNATPolicyMembers("tenant", rows, desired, nil))
	del, add := diffPolicyRouteWithLogical(rows, desired)
	require.Empty(t, del)
	require.Empty(t, add)
}

func TestNATGatewayLANBFD(t *testing.T) {
	f := newFakeController(t)
	c := f.fakeController
	v := &ovnv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: "tenant"}, Spec: ovnv1.VpcSpec{BFDPort: &ovnv1.BFDPort{Enabled: true, IP: "169.254.10.9/32"}}}
	gw := &ovnv1.VpcNatGateway{Spec: ovnv1.VpcNatGatewaySpec{LanBFD: true}}
	p := &corev1.Pod{}
	s := map[string]string{}
	const lan = "10.20.0.2"
	check := func(want string) {
		t.Helper()
		hop, err := c.bfdGatewayHop(v, gw, p, lan, s)
		require.NoError(t, err)
		require.Equal(t, want, hop)
	}
	check("")
	v.Status.BFDPort = ovnv1.BFDPortStatus{Name: "bfd@tenant", IP: v.Spec.BFDPort.IP}
	check("")
	require.Equal(t, "169.254.10.9", natGatewayBFDPeer(v))
	p.Spec.Containers = []corev1.Container{{Name: "bfdd", Env: []corev1.EnvVar{{Name: "BFD_PEER_IPS", Value: "169.254.10.9"}}}}
	ids := map[string]string{snatBFDOwner: v.Name}
	f.mockOvnClient.EXPECT().CreateBFD("bfd@tenant", lan, 1000, 1000, 3, ids).Return(&ovnnb.BFD{UUID: "session", ExternalIDs: ids}, nil)
	check(lan)
	check(lan)
	require.Equal(t, []string{"session"}, snatPolicySessions(&ovnv1.PolicyRoute{SNATRules: []string{"a"}, NextHopIP: lan}, s))
	f.mockOvnClient.EXPECT().FindBFD(ids).Return([]ovnnb.BFD{{UUID: "session", DstIP: lan}, {UUID: "orphan", DstIP: lan}}, nil)
	f.mockOvnClient.EXPECT().DeleteBFD("orphan").Return(nil)
	require.NoError(t, c.pruneSNATBFD(v.Name, s))
}

func TestMirrorRuleRejectsPartialEIP(t *testing.T) {
	e := &ovnv1.IptablesEIP{ObjectMeta: metav1.ObjectMeta{Name: "public", UID: "uid"}, Spec: ovnv1.IptablesEIPSpec{NatGwDp: "a"}, Status: ovnv1.IptablesEIPStatus{IP: "192.0.2.9"}}
	fip := &ovnv1.IptablesFIPRule{ObjectMeta: metav1.ObjectMeta{Name: "f", Labels: map[string]string{util.EipUIDLabel: "uid"}}, Spec: ovnv1.IptablesFIPRuleSpec{EIP: e.Name, InternalIP: "10.0.0.9"}, Status: ovnv1.IptablesFIPRuleStatus{Ready: true, V4ip: e.Status.IP, NatGwDp: "a", InternalIP: "10.0.0.9"}}
	fs := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	ds := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	ss := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	c := &Controller{iptablesFipsLister: listers.NewIptablesFIPRuleLister(fs), iptablesDnatRulesLister: listers.NewIptablesDnatRuleLister(ds), iptablesSnatRulesLister: listers.NewIptablesSnatRuleLister(ss)}
	require.NoError(t, fs.Add(fip))
	rule, err := c.mirrorRule(e, "b")
	require.NoError(t, err)
	require.Equal(t, []string{"fip", e.Status.IP, fip.Spec.InternalIP}, rule)
	d := &ovnv1.IptablesDnatRule{ObjectMeta: metav1.ObjectMeta{Name: "d"}, Spec: ovnv1.IptablesDnatRuleSpec{EIP: e.Name}}
	require.NoError(t, ds.Add(d))
	rule, err = c.mirrorRule(e, "b")
	require.NoError(t, err)
	require.Empty(t, rule)
	require.NoError(t, ds.Delete(d))
	fip = fip.DeepCopy()
	fip.Labels[util.EipUIDLabel] = "old"
	require.NoError(t, fs.Update(fip))
	rule, err = c.mirrorRule(e, "b")
	require.NoError(t, err)
	require.Empty(t, rule)
}

func TestStatelessReturnPathsUsePerInstanceAcks(t *testing.T) {
	gw := func(name, lan string) *ovnv1.VpcNatGateway {
		return &ovnv1.VpcNatGateway{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: ovnv1.VpcNatGatewaySpec{Vpc: "tenant", Subnet: "lan", LanIP: lan, DataplaneMode: util.NatDataplaneModeStatelessNft, ExternalSubnets: []string{"wan"}}}
	}
	a, b := gw("a", "10.20.0.2"), gw("b", "10.20.0.3")
	b.Spec.StatelessMirrorEIP = "web"
	e := &ovnv1.IptablesEIP{ObjectMeta: metav1.ObjectMeta{Name: "web", UID: "e", Annotations: map[string]string{util.BgpAnnotation: "true"}}, Spec: ovnv1.IptablesEIPSpec{NatGwDp: "a", V4ip: "192.0.2.10", ExternalSubnet: "wan", StatelessMirrorGateway: "b"}, Status: ovnv1.IptablesEIPStatus{Ready: true, IP: "192.0.2.10"}}
	f := &ovnv1.IptablesFIPRule{ObjectMeta: metav1.ObjectMeta{Name: "f", Labels: map[string]string{util.EipUIDLabel: "e"}}, Spec: ovnv1.IptablesFIPRuleSpec{EIP: "web", InternalIP: "10.20.0.10"}, Status: ovnv1.IptablesFIPRuleStatus{Ready: true, V4ip: e.Status.IP, NatGwDp: "a", InternalIP: "10.20.0.10"}}
	pod := func(n string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: util.GenNatGwPodName(n), Namespace: "kube-system", UID: types.UID(n), Annotations: map[string]string{util.VpcNatGatewayInitAnnotation: "true"}}, Spec: corev1.PodSpec{NodeName: n}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}, ContainerStatuses: []corev1.ContainerStatus{{Name: vpcNatGwContainerName, ContainerID: "c", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}
	}
	pa, pb := pod("a"), pod("b")
	rule := []string{"fip", e.Status.IP, f.Spec.InternalIP}
	b.Status.PrimaryBinding = mirrorAck(e, pa, rule)
	b.Status.MirrorBinding = mirrorAck(e, pb, rule)
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{VpcNatGateways: []*ovnv1.VpcNatGateway{a, b}, IptablesEIPs: []*ovnv1.IptablesEIP{e}, IptablesFIPs: []*ovnv1.IptablesFIPRule{f}, Pods: []*corev1.Pod{pa, pb}, Subnets: []*ovnv1.Subnet{{ObjectMeta: metav1.ObjectMeta{Name: "wan"}, Spec: ovnv1.SubnetSpec{Vlan: "2002", Provider: "wan.system.ovn"}}}})
	require.NoError(t, err)
	v := &ovnv1.Vpc{ObjectMeta: metav1.ObjectMeta{Name: "tenant"}, Spec: ovnv1.VpcSpec{PolicyRoutes: []*ovnv1.PolicyRoute{{StatelessEIP: "web", Action: ovnv1.PolicyRouteActionReroute}}}}
	check := func(want string) {
		t.Helper()
		r, err := fc.fakeController.resolveSNATPolicies(v, map[string]string{})
		require.NoError(t, err)
		require.Equal(t, want, r[0].NextHopIP)
		if want == "" {
			require.Equal(t, ovnv1.PolicyRouteActionDrop, r[0].Action)
		}
	}
	check("10.20.0.2,10.20.0.3")
	require.NoError(t, fc.fakeInformers.podInformer.Informer().GetStore().Delete(pa))
	check("10.20.0.3")
	pb = pb.DeepCopy()
	pb.Status.ContainerStatuses[0].ContainerID = "new"
	require.NoError(t, fc.fakeInformers.podInformer.Informer().GetStore().Update(pb))
	check("")
}
