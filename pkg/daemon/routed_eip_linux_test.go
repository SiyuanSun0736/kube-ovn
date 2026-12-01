package daemon

import (
	"testing"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestRoutedGatewayPeer(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "lab", Annotations: map[string]string{util.NatGwRoutedNADAnnotation: "transit"}}}
	for _, tc := range []struct {
		status string
		want   string
	}{
		{`[{"name":"lab/transit","interface":"net1","ips":["169.254.231.6"]}]`, "169.254.231.6"},
		{`[{"name":"other/transit","interface":"net1","ips":["169.254.231.6"]}]`, ""},
		{`[{"name":"lab/transit","interface":"net1","ips":["169.254.231.5"]}]`, ""},
		{`[]`, ""},
	} {
		pod.Annotations[nadv1.NetworkStatusAnnot] = tc.status
		got, err := util.RoutedGatewayPeer(pod)
		if tc.want == "" {
			require.Error(t, err)
			continue
		}
		require.NoError(t, err)
		require.Equal(t, tc.want, got.String())
	}
}
