package netconf

import "testing"

func TestRoutedTransportPool(t *testing.T) {
	for _, tc := range []struct{ cidr, pool, pod, want string }{
		{"169.254.8.0/30", "", "deployment-with-no-ordinal", "169.254.8.0/30"},
		{"", "169.254.8.0/29", "gateway-0", "169.254.8.0/30"},
		{"", "169.254.8.0/29", "gateway-1", "169.254.8.4/30"},
		{"", "169.254.8.0/29", "gateway-2", ""},
		{"", "169.254.8.0/29", "gateway-01", ""},
		{"", "169.254.8.0/29", "gateway", ""},
		{"", "169.254.8.4/29", "gateway-1", ""},
		{"169.254.8.0/30", "169.254.8.0/29", "gateway-1", ""},
	} {
		c := NetConf{RoutedVeth: &RoutedVeth{CIDR: tc.cidr, PoolCIDR: tc.pool}}
		c.Type = "kube-ovn"
		got, err := c.RoutedPodPrefix(tc.pod)
		if tc.want == "" {
			if err == nil {
				t.Errorf("%+v: got %s, expected error", tc, got)
			}
			continue
		}
		if err != nil || got.String() != tc.want {
			t.Errorf("%+v: got %s, %v", tc, got, err)
		}
	}
}
