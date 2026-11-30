#!/usr/bin/env bash
# Run in a disposable Linux mount+network namespace with its own /run/netns.
# Explicit routes stand in for ingress BGP/TC and OVN LAN next-hop selection.
set -euo pipefail
[[ $(readlink /proc/self/ns/net) != "$(readlink /proc/1/ns/net)" ]] || { echo 'requires isolated network namespace' >&2; exit 1; }
script=$(cd "$(dirname "$0")" && pwd)/nat-gateway.sh
tmp=$(mktemp -d)
prefix="shard-$$"
created=()
cleanup() {
    for ns in "${created[@]}"; do
        ip netns pids "$ns" | xargs -r kill || true
        ip netns del "$ns"
    done
    cat "$tmp/http.log" 2>/dev/null || true
    rm -rf "$tmp"
}
trap cleanup EXIT
for name in lan wan; do ip link add "br-$name" type bridge; ip link set "br-$name" up; done
attach() {
    local ns=$1 bridge=$2 dev=$3 ip4=$4 peer="p${1##*-}${3}"
    ip link add "$peer" type veth peer name "$dev" netns "$ns"
    ip link set "$peer" master "br-$bridge"; ip link set "$peer" up
    ip -n "$ns" link set "$dev" up; ip -n "$ns" addr add "$ip4" dev "$dev"
}
for name in a b client server; do
    ns="$prefix-$name"; ip netns add "$ns"; created+=("$ns"); ip -n "$ns" link set lo up
done
client="$prefix-client"; server="$prefix-server"
attach "$client" lan eth0 10.20.0.10/24
attach "$server" wan eth0 192.0.2.1/24
for n in 2 3; do
    ns="$prefix-a"; [[ $n == 2 ]] || ns="$prefix-b"
    attach "$ns" lan eth0 "10.20.0.$n/24"
    attach "$ns" wan net1 "192.0.2.$n/24"
    ip netns exec "$ns" sysctl -qw net.ipv4.ip_forward=1
    gw() { ip netns exec "$ns" env NAT_GW_ENV_FILE="$tmp/$ns.env" bash "$script" "$@"; }
    gw init eth0,net1 >/dev/null
    ip -n "$ns" route add default via 192.0.2.1 dev net1
    gw stateless-init
done
vip=198.51.100.10
primary="$prefix-a"; mirror="$prefix-b"
run_gw() { local ns=$1; shift; ip netns exec "$ns" env NAT_GW_ENV_FILE="$tmp/$ns.env" bash "$script" "$@"; }
ip -n "$primary" addr add "$vip/32" dev net1
ip -n "$server" route add "$vip/32" via 192.0.2.2
ip netns exec "$client" python3 -u -c 'from http.server import BaseHTTPRequestHandler
from socketserver import TCPServer
class H(BaseHTTPRequestHandler):
 def do_GET(self):
  self.send_response(200); self.end_headers(); self.wfile.write(self.client_address[0].encode())
TCPServer(("10.20.0.10",8080),H).serve_forever()' >"$tmp/http.log" 2>&1 &
for _ in {1..30}; do if ip netns exec "$client" curl -fsS --noproxy '*' http://10.20.0.10:8080/ >/dev/null; then break; fi; sleep 0.1; done
request() { ip netns exec "$server" curl -fsS --noproxy '*' --max-time 2 "http://$vip:$1/"; }
for mode in fip dnat; do
    # The previous negative test intentionally sent an unmapped (tracked) SYN.
    ip netns exec "$mirror" conntrack -F >/dev/null 2>&1
    if [[ $mode == fip ]]; then
        port=8080; rule=(fip "$vip" 10.20.0.10); map="$vip,10.20.0.10"; key=$vip
    else
        port=80; rule=(dnat "$vip" 10.20.0.10 tcp 80 8080); map="$vip,80,tcp,10.20.0.10,8080"; key="$vip,80,tcp"
    fi
    run_gw "$primary" "stateless-$mode-add" "$map"
    run_gw "$primary" stateless-primary-check "${rule[@]}"
    run_gw "$mirror" stateless-mirror-set "${rule[@]}"
    # Each direction crosses a different gateway. Then use the mirror for both directions.
    for path in '2 2' '2 3' '3 2' '3 3'; do
        read -r ingress egress <<< "$path"
        ip -n "$server" route replace "$vip/32" via "192.0.2.$ingress"
        ip -n "$client" route replace default via "10.20.0.$egress"
        [[ $(request "$port") == 192.0.2.1 ]]
    done
    for ns in "$primary" "$mirror"; do
        [[ -z $(ip netns exec "$ns" conntrack -L -p tcp 2>/dev/null) ]]
    done
    run_gw "$mirror" stateless-mirror-set
    if request "$port" 2>/dev/null; then echo 'removed mirror still serves traffic' >&2; exit 1; fi
    run_gw "$primary" "stateless-$mode-del" "$key"
    if run_gw "$primary" stateless-primary-check "${rule[@]}"; then exit 1; fi
done
echo 'PASS: asymmetric FIP and exclusive DNAT, mirror-only traffic and withdrawal'
