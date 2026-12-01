package util

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ovn "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
)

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
