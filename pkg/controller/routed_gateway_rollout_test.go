package controller

import (
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestRoutedRolloutReconcile(t *testing.T) {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: util.VpcNatConfig, Namespace: "kube-system"}, Data: map[string]string{"image": "old", "routedRolloutImage": "candidate"}}
	fc, err := newFakeControllerWithOptions(t, &FakeControllerOptions{ConfigMaps: []*corev1.ConfigMap{cm}})
	require.NoError(t, err)
	gw := &kubeovnv1.VpcNatGateway{ObjectMeta: metav1.ObjectMeta{Name: "test", Annotations: map[string]string{util.NatGwRoutedNADAnnotation: "transfer", routedRolloutKey: `{"run":"r1","image":"candidate","partition":1}`}}}
	base := &appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{Replicas: ptr.To(int32(2)), Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "vpc-nat-gw", Image: "old"}}}}}}
	first := base.DeepCopy()
	require.NoError(t, fc.fakeController.setRoutedRollout(gw, first))
	require.True(t, routedRolloutChanged(base, first))
	for range 2 {
		generated := base.DeepCopy()
		require.NoError(t, fc.fakeController.setRoutedRollout(gw, generated))
		require.False(t, routedRolloutChanged(first, generated))
		require.Equal(t, int32(1), *generated.Spec.UpdateStrategy.RollingUpdate.Partition)
		require.Equal(t, "candidate", generated.Spec.Template.Spec.Containers[0].Image)
	}
	for _, raw := range []string{`{"run":"r1","image":"other","partition":1}`, `{"run":"r1","image":"candidate"}`, `{"run":"r1","image":"candidate","partition":2}`} {
		gw.Annotations[routedRolloutKey] = raw
		require.Error(t, fc.fakeController.setRoutedRollout(gw, base.DeepCopy()))
	}
}
