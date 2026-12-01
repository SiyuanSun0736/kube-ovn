package util

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	ovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
)

const (
	NatGatewayHANeighborMAC    = "ovn.kubernetes.io/ha-next-hop-mac"
	NatGatewayHARoutedEIP      = "ovn.kubernetes.io/ha-routed-eip"
	NatGatewayHADrainConfirmed = "ovn.kubernetes.io/ha-drain-confirmed"
	NatGatewayHAARPGuard       = "ovn.kubernetes.io/ha-arp-guard"
	NatGatewayHAMaxGuardAge    = 35 * time.Second
)

func NatGatewayHANextHopMAC(g *ovnv1.VpcNatGateway) (string, error) {
	mac, err := net.ParseMAC(g.Annotations[NatGatewayHANeighborMAC])
	if err != nil || len(mac) != 6 || mac[0]&1 != 0 || mac.String() == "00:00:00:00:00:00" {
		return "", fmt.Errorf("gateway %s: %s must be a unicast Ethernet MAC", g.Name, NatGatewayHANeighborMAC)
	}
	return mac.String(), nil
}

// The guard acknowledges a specific container and host veth, not just a Pod name.
func NatGatewayGuardIndex(p *corev1.Pod, now time.Time) int {
	instance, value, ok := strings.Cut(p.Annotations[NatGatewayHAARPGuard], "|")
	if !ok || instance != NatGatewayInstance(p) || instance == "" {
		return 0
	}
	index, stamp, ok := strings.Cut(value, "|")
	if !ok {
		return 0
	}
	n, err := strconv.Atoi(index)
	t, parseErr := strconv.ParseInt(stamp, 10, 64)
	if err != nil || parseErr != nil || n <= 0 || now.Sub(time.Unix(t, 0)) > NatGatewayHAMaxGuardAge {
		return 0
	}
	return n
}

func NatGatewayDrainToken(g *ovnv1.VpcNatGateway, p *corev1.Pod) string {
	return fmt.Sprintf("%s/%d/%s/%s/%s", g.UID, g.Generation, p.UID, g.Status.HA.EIPUID, g.Status.HA.DrainID)
}
