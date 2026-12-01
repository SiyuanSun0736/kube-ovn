package speaker

import (
	"testing"

	"github.com/stretchr/testify/require"
	apps "k8s.io/api/apps/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	ovn "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestSpeakerHASecondaryWithoutPrimary(t *testing.T) {
	ns := "kube-system"
	g := &ovn.VpcNatGateway{ObjectMeta: metav1.ObjectMeta{Name: "public"}}
	e := &ovn.IptablesEIP{ObjectMeta: metav1.ObjectMeta{Name: "e", UID: "id", Annotations: map[string]string{util.BgpAnnotation: "true"}}, Spec: ovn.IptablesEIPSpec{V4ip: "192.0.2.9", NatGwDp: g.Name}}
	q := &core.Pod{ObjectMeta: metav1.ObjectMeta{Name: util.GenNatGwName(g.Name) + "-1", UID: "uid", Namespace: ns, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(&apps.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: util.GenNatGwName(g.Name)}}, apps.SchemeGroupVersion.WithKind("StatefulSet"))}}, Spec: core.PodSpec{NodeName: "node-b"}, Status: core.PodStatus{Phase: core.PodRunning, Conditions: []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}, ContainerStatuses: []core.ContainerStatus{{Name: "vpc-nat-gw", ContainerID: "containerd://a", State: core.ContainerState{Running: &core.ContainerStateRunning{}}}}}}
	g.Status.HA = &ovn.NatGatewayHAStatus{EIP: e.Name, EIPUID: string(e.UID), IP: e.Spec.V4ip, Mapping: "rule", Secondary: ovn.NatGatewayMember{Node: "node-b", Instance: util.NatGatewayInstance(q), Veth: 72}}
	idx := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, idx.Add(q))
	c := Controller{config: &Configuration{NodeName: "node-b", VpcNatGwNamespace: ns, EnableTcBpfRedirect: true}, gwPodsLister: corelisters.NewPodLister(idx)}
	require.Equal(t, q, c.localHAMember(g, e))
	c.config.EnableTcBpfRedirect = false
	require.Nil(t, c.localHAMember(g, e))
	c.config.EnableTcBpfRedirect = true
	next := q.DeepCopy()
	next.Status.ContainerStatuses[0].ContainerID = "containerd://b"
	require.NoError(t, idx.Update(next))
	require.Nil(t, c.localHAMember(g, e))
}
