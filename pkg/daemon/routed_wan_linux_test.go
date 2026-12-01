package daemon

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestRoutedWANTables(t *testing.T) {
	vip := netip.MustParseAddr("192.0.2.9")
	w, err := parseRoutedWAN(`[{"prefix":"192.0.2.0/24","priority":2501,"table":5201},{"prefix":"192.0.2.9/32","priority":2501,"table":5202}]`)
	require.NoError(t, err)
	rules := wantedWANRules(w, vip, "korv01234567")
	require.Equal(t, []vipWANRule{{vip, "", unix.RT_TABLE_MAIN, 2500}, {vip, "korv01234567", 5202, 2501}}, rules)
	for _, k := range rules {
		r := k.rule()
		key, ok := ownedWANRule(*r)
		require.True(t, ok)
		require.Equal(t, k, key)
		r.Protocol = 0
		_, ok = ownedWANRule(*r)
		require.False(t, ok)
	}
	require.Empty(t, wantedWANRules(w, netip.MustParseAddr("198.51.100.20"), "veth"))
	for _, raw := range []string{`[{"prefix":"192.0.2.1/24","priority":100,"table":300}]`, `[{"prefix":"192.0.2.0/24","priority":100,"table":254}]`, `[{"prefix":"::/0","priority":100,"table":300}]`} {
		_, err = parseRoutedWAN(raw)
		require.Error(t, err)
	}
}
