package daemon

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestRoutedHealthReaderTransition(t *testing.T) {
	const vip = "192.0.2.8"
	now := time.Now().Truncate(time.Second)
	old := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "old", Name: "gw-0", Namespace: "lab", Annotations: map[string]string{util.LegacyRoutedVIPHealthAnnotation: "old " + vip}}}
	client := fake.NewSimpleClientset(old.DeepCopy())
	c := Controller{config: &Configuration{NodeName: "lab", KubeClient: client}}
	legacy := func(p *corev1.Pod) bool {
		fields := strings.Fields(p.Annotations[util.LegacyRoutedVIPHealthAnnotation])
		return len(fields) > 1 && fields[0] == string(p.UID) && slices.Contains(fields[1:], vip)
	}
	require.True(t, legacy(old))
	require.False(t, util.RoutedVIPHealthy(old, vip))
	fail := false
	client.PrependReactor("patch", "pods", func(ktesting.Action) (bool, runtime.Object, error) {
		if fail {
			return true, nil, errors.New("test: unavailable API")
		}
		return false, nil, nil
	})
	write := func(p *corev1.Pod, vips []string, when time.Time) *corev1.Pod {
		t.Helper()
		c.publishRoutedHealth(map[string]*corev1.Pod{"lab/gw": p}, map[*corev1.Pod][]string{p: vips}, when)
		got, err := client.CoreV1().Pods("lab").Get(t.Context(), p.Name, metav1.GetOptions{})
		require.NoError(t, err)
		return got
	}
	// Seed an already elapsed observation: no 30-second sleep or clock races.
	p := write(old, []string{vip}, now.Add(-time.Minute))
	require.True(t, legacy(p))
	require.False(t, util.RoutedVIPHealthy(p, vip))
	fail = true
	got := write(p, []string{vip}, now)
	require.Equal(t, p.Annotations, got.Annotations)
	require.True(t, legacy(got))
	require.False(t, util.RoutedVIPHealthy(got, vip))
	fail = false
	got = write(got, []string{vip}, now)
	require.True(t, legacy(got))
	require.True(t, util.RoutedVIPHealthy(got, vip))
	replaced := got.DeepCopy()
	replaced.UID = "new"
	require.False(t, legacy(replaced))
	require.False(t, util.RoutedVIPHealthy(replaced, vip))
	got = write(got, nil, now)
	require.False(t, legacy(got))
	require.False(t, util.RoutedVIPHealthy(got, vip))
}
