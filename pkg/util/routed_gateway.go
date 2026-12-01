package util

import (
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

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

// A positive WAN health observation is a lease, not a permanent grant. Both
// consumers expire it even if the daemon stops or cannot write the API.
const (
	// Legacy readers expect UID followed only by VIPs. Never parse this key as a lease.
	LegacyRoutedVIPHealthAnnotation = "ovn.kubernetes.io/routed-vip-health"
	RoutedVIPHealthAnnotation       = "ovn.kubernetes.io/routed-vip-health-v2"
	routedHealthLifetime            = 30 * time.Second
)

func routedHealthFields(raw, uid string, now time.Time) ([]string, time.Duration) {
	fields := strings.Fields(raw)
	if len(fields) < 3 || uid == "" || fields[0] != uid {
		return nil, 0
	}
	ts, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return nil, 0
	}
	age := now.Sub(time.Unix(ts, 0))
	if age < 0 || age >= routedHealthLifetime {
		return nil, 0
	}
	return fields[2:], age
}

func RoutedVIPHealthValue(p *corev1.Pod, vips []string, observed time.Time) string {
	uid := string(p.UID)
	if len(vips) == 0 {
		return uid
	}
	raw := p.Annotations[RoutedVIPHealthAnnotation]
	previous, age := routedHealthFields(raw, uid, observed)
	if slices.Equal(vips, previous) && age < routedHealthLifetime/3 {
		return raw
	}
	return uid + " " + strconv.FormatInt(observed.Unix(), 10) + " " + strings.Join(vips, " ")
}

func RoutedVIPHealthy(p *corev1.Pod, vip string) bool {
	vips, _ := routedHealthFields(p.Annotations[RoutedVIPHealthAnnotation], string(p.UID), time.Now())
	return slices.Contains(vips, vip)
}
