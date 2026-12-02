#!/usr/bin/env bash
# Run as root on Linux. Keep forwarding changes and CNI routes inside a disposable host netns.
set -euo pipefail
if [[ ${1:-} != --isolated ]]; then
    exec unshare --net --mount --propagation private -- "$0" --isolated
fi
peer_tool=$(dirname "$0")/../../hack/natgw-ptp-peer
export CNI_PATH=${CNI_PATH:-/opt/cni/bin} CNI_IFNAME=net1
pod=ptp-pod-$$
export CNI_NETNS=/run/netns/$pod
trap 'ip netns del "$pod" 2>/dev/null || true' EXIT
config='{"cniVersion":"0.4.0","name":"ptp-test","type":"ptp","ipMasq":false,"ipam":{"type":"static","addresses":[{"address":"169.254.173.2/30","gateway":"169.254.173.1"}],"routes":[{"dst":"0.0.0.0/0"}]}}'
for generation in 1 2; do
    export CNI_CONTAINERID="ptp-test-$$-$generation"
    ip netns add "$pod"
    CNI_COMMAND=ADD "$CNI_PATH/ptp" <<< "$config" >/dev/null
    peer=$("$peer_tool" "$CNI_NETNS")
    ip -4 addr show dev "$peer" | grep -Fq '169.254.173.1/32'
    ip -n "$pod" -4 route show default | grep -Fq 'via 169.254.173.1 dev net1'
    ip netns exec "$pod" ping -c 1 -W 2 169.254.173.1 >/dev/null
    CNI_COMMAND=DEL "$CNI_PATH/ptp" <<< "$config"
    if ip link show dev "$peer" >/dev/null 2>&1; then echo "stale peer $peer after DEL" >&2; exit 1; fi
    ip netns del "$pod"
    printf 'generation %s: ADD, resolve %s, ping, DEL passed\n' "$generation" "$peer"
done
