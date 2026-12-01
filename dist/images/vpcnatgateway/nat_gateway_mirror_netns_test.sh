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
        if [[ -e /run/netns/$ns ]]; then
            ip netns pids "$ns" | xargs -r kill || true
            ip netns del "$ns"
        fi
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
    ip -n "$ns" -4 addr flush dev net1
    ip netns exec "$ns" sysctl -qw net.ipv4.ip_forward=1
    gw() { ip netns exec "$ns" env NAT_GW_ENV_FILE="$tmp/$ns.env" bash "$script" "$@"; }
    gw init eth0,net1 >/dev/null
    ip -n "$ns" route add default via 192.0.2.1 dev net1 onlink
    gw stateless-init
done
vip=198.51.100.10
primary="$prefix-a"; mirror="$prefix-b"
run_gw() { local ns=$1; shift; ip netns exec "$ns" env GATEWAY_V4=192.0.2.1 NAT_GW_ENV_FILE="$tmp/$ns.env" bash "$script" "$@"; }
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
probe=203.0.113.1
ip -n "$server" addr add "$probe/32" dev lo
# The test router sends each probe reply directly back to its originating MAC.
# Use explicit neighbours/routes here to model the reflector and TC ingress.
for i in 2 3; do
    peer=panet1
    ns=$primary
    if [[ $i == 3 ]]; then peer=pbnet1; ns=$mirror; fi
    mac=$(ip -n "$ns" -o link show dev net1 | sed -n 's/.*link\/ether \([^ ]*\).*/\1/p')
    ip -n "$server" neigh replace "192.0.2.$i" lladdr "$mac" dev eth0 nud permanent
    tc qdisc add dev "$peer" clsact
    tc filter add dev "$peer" ingress protocol arp pref 5 flower skip_hw action drop
    ip -n "$ns" -4 addr flush dev net1
done
wan_mac=$(ip -n "$server" -o link show dev eth0 | sed -n 's/.*link\/ether \([^ ]*\).*/\1/p')
configure() {
    local ns=$1 peer=$2 node=$3 peer_index
    shift 3
    peer_index=$(ip -o link show dev "$peer" | cut -d: -f1)
    ip -n "$server" route replace "$vip/32" via "192.0.2.$node"
    local -a interfaces=()
    if [[ $ns == "$mirror" ]]; then interfaces=(eth0,net1); fi
    run_gw "$ns" ha-public-set "${interfaces[@]}" "$peer_index" 192.0.2.1 "$wan_mac" "$probe" "$@" || return 1
    ip -n "$ns" -o link show dev net1 | grep -q 'NOARP'
    [[ $(ip -n "$ns" -o -4 addr show dev net1 | awk '{print $4}') == "$vip/32" ]]
    ip -n "$ns" -4 neigh show to 192.0.2.1 dev net1 | grep -Fq "$wan_mac PERMANENT"
}
for mode in fip dnat; do
    # The previous negative test intentionally sent an unmapped (tracked) SYN.
    ip netns exec "$mirror" conntrack -F >/dev/null 2>&1
    if [[ $mode == fip ]]; then
        port=8080; rule=(fip "$vip" 10.20.0.10); map="$vip,10.20.0.10"; key=$vip
    else
        port=80; rule=(dnat "$vip" 10.20.0.10 tcp 80 8080); map="$vip,80,tcp,10.20.0.10,8080"; key="$vip,80,tcp"
    fi
    if [[ $mode == dnat ]]; then
        run_gw "$primary" dnat-add "$map"
        check=(ha-primary-dnat-check "${rule[@]:1}")
        # The primary's normal DNAT remains installed for eventual rollback.
    else
        run_gw "$primary" stateless-fip-add "$map"
        check=(stateless-primary-check "${rule[@]}")
    fi
    primary_dnat=$(ip netns exec "$primary" iptables -t nat -S SHARED_DNAT)
    mirror_dnat=$(ip netns exec "$mirror" iptables -t nat -S SHARED_DNAT)
    configure "$primary" panet1 2 "${rule[@]}"
    configure "$mirror" pbnet1 3 "${rule[@]}"
    # Handles stay stable on a health check. An out-of-band edit forces repair.
    table=(ip netns exec "$mirror" nft -a list table ip kube_ovn_stateless_mirror)
    before=$("${table[@]}")
    configure "$mirror" pbnet1 3 "${rule[@]}"
    [[ $("${table[@]}") == "$before" ]]
    ip netns exec "$mirror" nft flush chain ip kube_ovn_stateless_mirror pre
    configure "$mirror" pbnet1 3 "${rule[@]}"
    # HA programming keeps the primary's rollback rule and leaves the mirror's chain empty.
    [[ $(ip netns exec "$primary" iptables -t nat -S SHARED_DNAT) == "$primary_dnat" ]]
    [[ $(ip netns exec "$mirror" iptables -t nat -S SHARED_DNAT) == "$mirror_dnat" ]]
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
    run_gw "$primary" stateless-mirror-set
    # Removing the HA table leaves the primary's single-replica rules intact.
    run_gw "$primary" "${check[@]}"
    if [[ $mode == dnat ]]; then
        run_gw "$primary" dnat-del "$key"
    else
        run_gw "$primary" stateless-fip-del "$key"
    fi
    if run_gw "$primary" "${check[@]}"; then exit 1; fi
done
# Real UDP request/reply with ingress on the primary and reverse rewrite on the secondary.
run_gw "$primary" dnat-add "$vip,53,udp,10.20.0.10,8053"
configure "$primary" panet1 2 dnat "$vip" 10.20.0.10 udp 53 8053
configure "$mirror" pbnet1 3 dnat "$vip" 10.20.0.10 udp 53 8053
ip -n "$server" route replace "$vip/32" via 192.0.2.2
ip -n "$client" route replace default via 10.20.0.3
ip netns exec "$client" python3 -c 'import socket,sys
s=socket.socket(socket.AF_INET,socket.SOCK_DGRAM); s.bind(("10.20.0.10",8053));open(sys.argv[1],"w").close();msg,addr=s.recvfrom(64);s.sendto(msg,addr)' "$tmp/udp-ready" &
for _ in {1..50}; do [[ ! -f "$tmp/udp-ready" ]] || break; sleep 0.1; done
ip netns exec "$server" python3 -c 'import socket,sys
s=socket.socket(socket.AF_INET,socket.SOCK_DGRAM);s.settimeout(2);s.sendto(b"test",(sys.argv[1],53));assert s.recvfrom(64)==(b"test",(sys.argv[1],53))' "$vip"
# Temporarily enable ARP at the Pod end and force a real neighbour lookup.
# The gateway veth's ingress guard should count and drop the resulting request.
ip -n "$mirror" link set dev net1 arp on
ip -n "$mirror" neigh flush to 192.0.2.1 dev net1 nud permanent
if ip netns exec "$mirror" timeout 2 ping -n -c 1 -I "$vip" "$probe" >/dev/null; then
    echo 'the public path unexpectedly resolved a dynamic neighbour' >&2
    exit 1
fi
tc -s filter show dev pbnet1 ingress protocol arp | grep -Eq 'Sent [1-9][0-9]* bytes'
# Confirm that loss of the external path makes the actual namespace check fail.
valid_wan_mac=$wan_mac
wan_mac=02:00:00:af:00:01
if configure "$mirror" pbnet1 3 dnat "$vip" 10.20.0.10 udp 53 8053; then
    echo 'invalid permanent neighbour passed the return-path check' >&2
    exit 1
fi
wan_mac=$valid_wan_mac
configure "$mirror" pbnet1 3 dnat "$vip" 10.20.0.10 udp 53 8053
ip netns del "$mirror"
run_gw "$primary" ha-public-restore "$vip/24" 192.0.2.1
[[ $(ip -n "$primary" -o -4 addr show dev net1 | awk '{print $4}') == "$vip/24" ]]
if ip -n "$primary" -o link show dev net1 | grep -q 'NOARP'; then exit 1; fi
[[ -z $(ip -n "$primary" -4 neigh show to 192.0.2.1 dev net1 nud permanent) ]]
echo 'PASS: asymmetric FIP and exclusive TCP/UDP DNAT, mirror-only traffic and withdrawal'
