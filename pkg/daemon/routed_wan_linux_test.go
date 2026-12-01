package daemon

import (
	"errors"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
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

func TestWANVerificationIsPerVIP(t *testing.T) {
	a, b := netip.MustParseAddr("192.0.2.10"), netip.MustParseAddr("192.0.2.11")
	entries, err := parseRoutedWAN(`[{"prefix":"192.0.2.0/24","table":5201,"priority":2501}]`)
	require.NoError(t, err)
	for _, mode := range []string{"no-config", "missing-prefix", "add-error", "silent-add", "stale-delete-error", "readback-error", "restored"} {
		t.Run(mode, func(t *testing.T) {
			cfg := entries
			switch mode {
			case "no-config":
				cfg = nil
			case "missing-prefix":
				cfg = []routedWAN{{netip.PrefixFrom(b, 32), 5202, 2502}}
			}
			desired := map[vipWANRule]bool{}
			for _, vip := range []netip.Addr{a, b} {
				for _, k := range wantedWANRules(cfg, vip, "korv") {
					desired[k] = true
				}
			}
			var state []netlink.Rule
			if mode == "stale-delete-error" {
				state = append(state, *(vipWANRule{a, "korv", 5203, 2503}).rule())
			}
			calls := 0
			list := func(int) ([]netlink.Rule, error) {
				calls++
				if calls == 2 && mode == "readback-error" {
					return nil, errors.New("readback")
				}
				return state, nil
			}
			add := func(r *netlink.Rule) error {
				k, _ := ownedWANRule(*r)
				if k.vip == a && k.iif != "" {
					switch mode {
					case "add-error":
						return errors.New("write")
					case "silent-add":
						return nil
					}
				}
				state = append(state, *r)
				return nil
			}
			del := func(*netlink.Rule) error { return errors.New("stale rule") }
			result := reconcileWANRules("test", desired, list, add, del)
			require.Equal(t, mode == "restored", result[a])
			require.Equal(t, mode != "readback-error" && mode != "no-config", result[b])
		})
	}
}

func TestExplicitMainWAN(t *testing.T) {
	entries, err := parseRoutedWAN(`[{"prefix":"0.0.0.0/0","priority":2501,"table":254}]`)
	require.NoError(t, err)
	rules := wantedWANRules(entries, netip.MustParseAddr("192.0.2.10"), "korv")
	require.Len(t, rules, 2)
	require.Equal(t, "korv", rules[1].iif)
	require.Equal(t, unix.RT_TABLE_MAIN, rules[1].table)
	_, err = parseRoutedWAN(`[{"prefix":"0.0.0.0/0","priority":2501,"table":254},{"prefix":"192.0.2.1/32","priority":2502,"table":5001}]`)
	require.Error(t, err)
}
