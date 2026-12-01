#!/usr/bin/env bash
# Run on Linux as root with the built kube-ovn CNI binary in CNI_PATH. The host end also lives in a test netns.
set -euo pipefail
: "${CNI_PATH:=/opt/cni/bin}"
export CNI_PATH
tmp=$(mktemp -d)
host=ko-rv-host-$$
pod=ko-rv-pod-$$
backend=ko-rv-backend-$$
trap '[[ -z ${server_pid:-} ]] || kill "$server_pid" 2>/dev/null || true; ip netns del "$backend" 2>/dev/null || true; ip netns del "$pod" 2>/dev/null || true; ip netns del "$host" 2>/dev/null || true; rm -rf "$tmp"' EXIT
ip netns add "$host"
ip netns add "$pod"
ip -n "$pod" link set lo up
export CNI_CONTAINERID="rv-test-$$" CNI_NETNS="/run/netns/$pod" CNI_IFNAME=net1
conf='{"cniVersion":"1.0.0","name":"test-routed-wan","type":"kube-ovn","routedVeth":{"cidr":"169.254.100.0/30"}}'
plugin=${CNI_PATH%%:*}/kube-ovn
cni() { ip netns exec "$host" env CNI_COMMAND="$1" "$plugin"; }
result=$(cni ADD <<<"$conf")
cni ADD <<<"$conf" >/dev/null
if CNI_CONTAINERID=conflicting-sandbox cni ADD <<<"$conf"; then exit 1; fi
CNI_CONTAINERID=conflicting-sandbox CNI_NETNS= cni DEL <<<"$conf"
cni CHECK <<<"$(jq --argjson result "$result" '.prevResult=$result' <<<"$conf")"
hostdev=$(jq -er '.interfaces[] | select(.sandbox == null) | .name' <<<"$result")
ip -n "$host" -d -j link show "$hostdev" | jq -e '.[0] | .linkinfo.info_kind == "veth" and .master == null' >/dev/null
expected='default via 169.254.100.1 dev net1'
[[ $(ip -n "$pod" -4 route show default) == "$expected"* ]]
script=$(dirname "$(realpath "$0")")/nat-gateway.sh
export NAT_GW_ROUTED_VETH=true NAT_GW_ENV_FILE="$tmp/interfaces" GATEWAY_V4=203.0.113.65
# The normal EIP handler requires initialized NAT chains. Create only the sentinel it reads.
ip netns exec "$pod" iptables -t nat -N SNAT_FILTER
ip netns exec "$pod" iptables -t nat -N SHARED_SNAT
ip netns exec "$pod" iptables -t nat -A SNAT_FILTER -j SHARED_SNAT
run_gw() { ip netns exec "$pod" bash "$script" "$@"; }
ip -n "$pod" addr add 203.0.113.82/32 dev lo label lo:ko-vip
run_gw eip-add 203.0.113.80/26
run_gw eip-add 203.0.113.80/26
ip -n "$pod" -4 -o addr show dev lo label lo:ko-eip | grep -F '203.0.113.80/32'
[[ $(ip -n "$pod" -4 route show default) == "$expected"* ]]
ip -n "$host" route add 203.0.113.80/32 via 169.254.100.2 dev "$hostdev"
# Send real FIP and DNAT traffic over net1. The backend reports the client's address.
ip netns add "$backend"
ip link add eth0 netns "$pod" type veth peer name eth0 netns "$backend"
ip -n "$backend" link set lo up
ip -n "$backend" link set eth0 up
ip -n "$pod" link set eth0 up
ip -n "$pod" addr add 10.20.0.1/24 dev eth0
ip -n "$backend" addr add 10.20.0.80/24 dev eth0
ip -n "$backend" addr add 10.20.0.81/24 dev eth0
ip -n "$backend" route add default via 10.20.0.1
ip netns exec "$pod" sysctl -qw net.ipv4.ip_forward=1
for chain in EXCLUSIVE_DNAT EXCLUSIVE_SNAT SHARED_DNAT HAIRPIN_FIP; do
    ip netns exec "$pod" iptables -t nat -N "$chain"
done
run_gw stateless-init
run_gw stateless-fip-add '203.0.113.80,10.20.0.80'
run_gw eip-add 203.0.113.81/26
run_gw stateless-dnat-add '203.0.113.81,443,tcp,10.20.0.81,8443'
ip -n "$host" route add 203.0.113.81/32 via 169.254.100.2 dev "$hostdev"
ip netns exec "$backend" python3 -c '
from http.server import BaseHTTPRequestHandler
from socketserver import TCPServer
class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.end_headers()
        self.wfile.write(self.client_address[0].encode())
TCPServer(("0.0.0.0", 8443), Handler).serve_forever()' &
server_pid=$!
request() { ip netns exec "$host" curl --noproxy "*" -fsS --max-time 2 "http://$1/"; }
for _ in {1..20}; do
    if request 203.0.113.80:8443 >/dev/null 2>&1; then break; fi
    sleep 0.1
done
[[ $(request 203.0.113.80:8443) == 169.254.100.1 ]]
[[ $(request 203.0.113.81:443) == 169.254.100.1 ]]
ip netns exec "$host" ping -c1 -W1 203.0.113.80
ip netns exec "$backend" nstat -az IcmpInEchos | awk '$1=="IcmpInEchos" && $2>0 {seen=1} END {exit !seen}'
run_gw eip-del 203.0.113.81/26
run_gw eip-del 203.0.113.80/26
run_gw eip-del 203.0.113.80/26 203.0.113.82/32
[[ -z $(ip -n "$pod" -4 -o addr show dev lo label lo:ko-eip) ]]
ip -n "$pod" -4 -o addr show dev lo label lo:ko-vip | grep -F '203.0.113.82/32'
CNI_NETNS= cni DEL <<<"$conf"
cni DEL <<<"$conf"
[[ -z $(ip -n "$host" -o link show type veth) ]]
cni ADD <<<"$conf" >/dev/null  # The sole usable Pod address is available again.
cni DEL <<<"$conf"
