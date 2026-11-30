#!/usr/bin/env bash
# Run in a disposable Linux mount+network namespace with its own /run/netns.
# Linux multipath stands in for the OVN next-hop set tested by the controller tests.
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
    gw snat-add "192.0.2.$n,10.20.0.0/24" >/dev/null
    if gw snat-shard-check "192.0.2.$n"; then echo 'missing default accepted' >&2; exit 1; fi
    ip -n "$ns" route add default via 192.0.2.1 dev net1
    gw snat-shard-check "192.0.2.$n"
    if gw snat-shard-check 192.0.2.99; then echo 'wrong EIP accepted' >&2; exit 1; fi
done
ip netns exec "$client" sysctl -qw net.ipv4.fib_multipath_hash_policy=1
ip -n "$client" route add default nexthop via 10.20.0.2 nexthop via 10.20.0.3
ip netns exec "$server" python3 -u -c 'from http.server import BaseHTTPRequestHandler
from socketserver import TCPServer
class Handler(BaseHTTPRequestHandler):
 def do_GET(self):
  self.send_response(200); self.end_headers(); self.wfile.write(self.client_address[0].encode())
TCPServer(("192.0.2.1", 8080), Handler).serve_forever()' >"$tmp/server.log" 2>&1 &
request() { ip netns exec "$client" curl --fail --silent --noproxy '*' --max-time 2 http://192.0.2.1:8080/; }
for _ in {1..20}; do if request >/dev/null; then break; fi; sleep 0.1; done
for _ in {1..64}; do request; echo; done >"$tmp/sources"
grep -Fxq 192.0.2.2 "$tmp/sources" && grep -Fxq 192.0.2.3 "$tmp/sources" || { echo 'did not use both shards' >&2; exit 1; }
ip -n "$client" route replace default via 10.20.0.3
ip -n "$prefix-a" link set eth0 down
for _ in {1..8}; do [[ $(request) == 192.0.2.3 ]]; done
echo 'PASS: both EIPs served connections; new connections use the surviving shard'
