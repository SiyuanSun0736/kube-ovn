package daemon

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/utils/ptr"

	"github.com/kubeovn/kube-ovn/pkg/util"
)

// Opt-in API migration probe. The Pod has a scheduling gate, no routed gateway
// labels and no external attachment. No traffic is diverted and no node is drained.
func TestRoutedHealthJFCSAPI(t *testing.T) {
	config := os.Getenv("JFCS_LEASE_TEST_KUBECONFIG")
	if config == "" {
		t.Skip("JFCS API fixture not requested")
	}
	cfg, err := clientcmd.BuildConfigFromFlags("", config)
	require.NoError(t, err)
	cfg.Timeout = 10 * time.Second
	client, err := kubernetes.NewForConfig(cfg)
	require.NoError(t, err)
	ctx := t.Context()
	n, err := client.CoreV1().Nodes().Get(ctx, "jfcs1001", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "jfcs1001", n.Name)
	ns, err := client.CoreV1().Namespaces().Get(ctx, "rv5278", metav1.GetOptions{})
	require.NoError(t, err)
	require.Equal(t, "rv5278", ns.Labels["test-run"])
	pods := client.CoreV1().Pods(ns.Name)
	p, err := pods.Create(ctx, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "wan-lease-probe-", Labels: map[string]string{"test-run": "rv5278-lease"}},
		Spec:       corev1.PodSpec{AutomountServiceAccountToken: ptr.To(false), SchedulingGates: []corev1.PodSchedulingGate{{Name: "test.kubeovn.io/lease-only"}}, Containers: []corev1.Container{{Name: "never-started", Image: "registry.k8s.io/pause:3.10"}}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)
	uid := p.UID
	name := p.Name
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		require.NoError(t, pods.Delete(cleanup, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}, GracePeriodSeconds: ptr.To[int64](0)}))
	})
	require.Empty(t, p.Spec.NodeName)
	require.NotEmpty(t, p.Spec.SchedulingGates)
	const vip = "192.0.2.8"
	legacy := string(uid) + " " + vip
	require.NoError(t, util.PatchAnnotations(pods, name, util.KVPatch{util.LegacyRoutedVIPHealthAnnotation: legacy}))
	read := func() *corev1.Pod {
		t.Helper()
		obj, e := pods.Get(ctx, name, metav1.GetOptions{})
		require.NoError(t, e)
		require.Equal(t, uid, obj.UID)
		return obj
	}
	p = read()
	require.False(t, util.RoutedVIPHealthy(p, vip))
	t.Logf("legacy-only: pod=%s uid=%s v2 rejected", name, uid)
	c := Controller{config: &Configuration{NodeName: "jfcs1001", KubeClient: client}}
	write := func(obj *corev1.Pod, at time.Time) {
		c.publishRoutedHealth(map[string]*corev1.Pod{name: obj}, map[*corev1.Pod][]string{obj: {vip}}, at)
	}
	// Age the first observation by 20s, then use real elapsed time to cross expiry.
	observed := time.Now().Truncate(time.Second).Add(-20 * time.Second)
	write(p, observed)
	p = read()
	require.Equal(t, legacy, p.Annotations[util.LegacyRoutedVIPHealthAnnotation])
	require.True(t, util.RoutedVIPHealthy(p, vip))
	t.Log("compatible writer: both formats accepted")
	wrong := p.DeepCopy()
	wrong.UID = "not-the-fixture-uid"
	write(wrong, time.Now())
	after := read()
	require.Equal(t, legacy, after.Annotations[util.LegacyRoutedVIPHealthAnnotation])
	require.Equal(t, p.Annotations[util.RoutedVIPHealthAnnotation], after.Annotations[util.RoutedVIPHealthAnnotation])
	require.Eventually(t, func() bool { return !util.RoutedVIPHealthy(read(), vip) }, 16*time.Second, 500*time.Millisecond)
	t.Log("API rejected stale UID, previous v2 lease expired, v1 unchanged")
	write(after, time.Now())
	p = read()
	require.True(t, util.RoutedVIPHealthy(p, vip))
	require.Equal(t, legacy, p.Annotations[util.LegacyRoutedVIPHealthAnnotation])
	t.Log("correct writer: both formats restored")
}
