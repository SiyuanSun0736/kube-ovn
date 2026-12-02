package controller

import (
	"fmt"
	"testing"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	nadutils "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/utils"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestPTPGatewayAttachment(t *testing.T) {
	nad := &nadv1.NetworkAttachmentDefinition{ObjectMeta: metav1.ObjectMeta{Name: "transport", Namespace: "tenant"}, Spec: nadv1.NetworkAttachmentDefinitionSpec{Config: `{"type":"ptp","ipam":{"type":"static"}}`}}
	gw := &kubeovnv1.VpcNatGateway{ObjectMeta: metav1.ObjectMeta{Name: "gw"}, Spec: kubeovnv1.VpcNatGatewaySpec{PTPNAD: nad.Name, Namespace: nad.Namespace, Subnet: "lan", LanIP: "10.0.0.2"}}
	lan := &kubeovnv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "lan"}, Spec: kubeovnv1.SubnetSpec{Provider: util.OvnProvider}}
	collision := &kubeovnv1.Subnet{ObjectMeta: metav1.ObjectMeta{Name: "unused"}, Spec: kubeovnv1.SubnetSpec{Provider: "transport.tenant"}}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{Subnets: []*kubeovnv1.Subnet{lan, collision}, NetworkAttachments: []*nadv1.NetworkAttachmentDefinition{nad}, VpcNatGateways: []*kubeovnv1.VpcNatGateway{gw}})
	require.NoError(t, err)
	c := fc.fakeController
	sts, err := c.genNatGwStatefulSet(gw, nil, 0)
	require.NoError(t, err)
	ann := sts.Spec.Template.Annotations
	require.EqualValues(t, 1, *sts.Spec.Replicas)
	require.Equal(t, "false", ann[fmt.Sprintf(util.DefaultRouteAnnotationTemplate, util.OvnProvider)])
	require.Equal(t, "10.0.0.2", ann[util.IPAddressAnnotation])
	require.Equal(t, "tenant/transport", ann[util.NatGwPTPNADAnnotation])
	nets, err := nadutils.ParseNetworkAnnotation(ann[nadv1.NetworkAttachmentAnnot], nad.Namespace)
	require.NoError(t, err)
	require.Len(t, nets, 1)
	require.Equal(t, "net1", nets[0].InterfaceRequest)
	require.Contains(t, sts.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: "NAT_GW_PTP_TRANSPORT", Value: "true"})
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "gw-0", Namespace: nad.Namespace, Annotations: ann}}
	managed, err := c.getPodAttachmentNet(pod)
	require.NoError(t, err)
	require.Empty(t, managed)
	require.ErrorContains(t, c.execNatGwRules(pod, natGwEipAdd, []string{"192.0.2.1/32"}), "cannot assign EIP")
	require.NoError(t, c.execNatGwRules(pod, natGwEipDel, []string{"192.0.2.1/32"}))
	require.NoError(t, c.setPTPNetworks(gw, ann, `[{"name":"api","interface":"net2"}]`))
	nets, err = nadutils.ParseNetworkAnnotation(ann[nadv1.NetworkAttachmentAnnot], nad.Namespace)
	require.NoError(t, err)
	require.Len(t, nets, 2)
	require.Equal(t, "net2", nets[1].InterfaceRequest)
	for _, bad := range []string{"other@net1", "transport", `[null]`} {
		require.Error(t, c.setPTPNetworks(gw, ann, bad))
	}
	eip := &kubeovnv1.IptablesEIP{Spec: kubeovnv1.IptablesEIPSpec{NatGwDp: gw.Name}}
	require.ErrorContains(t, c.rejectPTPEIP(eip), "transport-only")
	gw = gw.DeepCopy()
	gw.Spec.PTPNAD = "absent"
	_, err = c.genNatGwStatefulSet(gw, nil, 0)
	require.ErrorContains(t, err, "absent")
}
