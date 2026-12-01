package util

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestRoutedHealthLease(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	vip := "192.0.2.8"
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "current", Annotations: map[string]string{RoutedVIPHealthAnnotation: "current " + vip}}}
	require.False(t, RoutedVIPHealthy(p, vip), "old format cannot grant a lease")
	positive := RoutedVIPHealthValue(p, []string{vip}, now)
	p.Annotations[RoutedVIPHealthAnnotation] = positive
	require.True(t, RoutedVIPHealthy(p, vip))
	require.False(t, RoutedVIPHealthy(p, "192.0.2.9"))
	require.Equal(t, positive, RoutedVIPHealthValue(p, []string{vip}, now.Add(time.Second)))
	for _, at := range []time.Time{now.Add(-time.Second), now.Add(routedHealthLifetime)} {
		v, _ := routedHealthFields(positive, "current", at)
		require.Empty(t, v)
	}
	p.UID = "replacement"
	require.False(t, RoutedVIPHealthy(p, vip))
	p.Annotations[RoutedVIPHealthAnnotation] = RoutedVIPHealthValue(p, nil, now)
	require.False(t, RoutedVIPHealthy(p, vip))
	p.Annotations[RoutedVIPHealthAnnotation] = RoutedVIPHealthValue(p, []string{vip}, now)
	require.True(t, RoutedVIPHealthy(p, vip))
}
