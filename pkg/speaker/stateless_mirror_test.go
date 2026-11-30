package speaker

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	ovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	listers "github.com/kubeovn/kube-ovn/pkg/client/listers/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestMirrorRequiresCurrentInstance(t *testing.T) {
	pi := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	gi := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	c := &Controller{config: &Configuration{VpcNatGwNamespace: "system", NodeName: "n2", EnableTcBpfRedirect: true}, natgatewayLister: listers.NewVpcNatGatewayLister(gi), gwPodsLister: corelisters.NewPodLister(pi)}
	e := &ovnv1.IptablesEIP{ObjectMeta: metav1.ObjectMeta{Name: "public", UID: "e"}, Spec: ovnv1.IptablesEIPSpec{NatGwDp: "a", StatelessMirrorGateway: "b", V4ip: "192.0.2.10"}, Status: ovnv1.IptablesEIPStatus{IP: "192.0.2.10"}}
	gw := &ovnv1.VpcNatGateway{ObjectMeta: metav1.ObjectMeta{Name: "b"}, Spec: ovnv1.VpcNatGatewaySpec{StatelessMirrorEIP: e.Name, DataplaneMode: util.NatDataplaneModeStatelessNft}, Status: ovnv1.VpcNatGatewayStatus{MirrorBinding: "e 192.0.2.10 p/container fip"}}
	require.NoError(t, gi.Add(gw))
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: util.GenNatGwPodName("b"), Namespace: "system", UID: "p"}, Spec: corev1.PodSpec{NodeName: "n2"}, Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}, ContainerStatuses: []corev1.ContainerStatus{{Name: "vpc-nat-gw", ContainerID: "container", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}}
	require.NoError(t, pi.Add(p))
	selected, ok := c.localMirrorEIP(e)
	require.True(t, ok)
	require.Equal(t, "b", selected.Spec.NatGwDp)
	require.Equal(t, "a", e.Spec.NatGwDp)
	p = p.DeepCopy()
	p.Status.ContainerStatuses[0].ContainerID = "replacement"
	require.NoError(t, pi.Update(p))
	selected, ok = c.localMirrorEIP(e)
	require.False(t, ok)
	require.Nil(t, selected)
}
