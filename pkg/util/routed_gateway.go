package util

import (
	"fmt"
	"net/netip"
	"strconv"
	"strings"

	nadutils "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/utils"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// RoutedEIPProtocol identifies host routes installed for routed gateway VIPs.
const RoutedEIPProtocol = 197

func RoutedGatewayPeer(pod *corev1.Pod) (netip.Addr, error) {
	statuses, err := nadutils.GetNetworkStatus(pod)
	if err != nil {
		return netip.Addr{}, err
	}
	name := pod.Namespace + "/" + pod.Annotations[NatGwRoutedNADAnnotation]
	for _, s := range statuses {
		if s.Name != name || s.Interface != "net1" || len(s.IPs) != 1 {
			continue
		}
		peer, err := netip.ParseAddr(s.IPs[0])
		if err == nil && peer.Is4() && netip.PrefixFrom(peer, 30).Masked().Addr().Next().Next() == peer {
			return peer, nil
		}
	}
	return netip.Addr{}, fmt.Errorf("missing routed net1 address on %s/%s for %s", pod.Namespace, pod.Name, name)
}

func IsRoutedGatewayMember(pod *corev1.Pod) bool {
	name := pod.Labels[VpcNatGatewayNameLabel]
	if name == "" || pod.Annotations[NatGwRoutedNADAnnotation] == "" {
		return false
	}
	sts := GenNatGwName(name)
	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.APIVersion != "apps/v1" || owner.Kind != "StatefulSet" || owner.Name != sts {
		return false
	}
	suffix, ok := strings.CutPrefix(pod.Name, sts+"-")
	ordinal, err := strconv.ParseUint(suffix, 10, 31)
	return ok && err == nil && strconv.FormatUint(ordinal, 10) == suffix
}
