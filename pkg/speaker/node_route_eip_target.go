//go:build linux

package speaker

import (
	"errors"
	"fmt"
	"net"

	nadutils "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/utils"
	"github.com/vishvananda/netlink"
	corev1 "k8s.io/api/core/v1"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

// getNatGwTCRedirectTarget 获取 EIP 对应的 NAT 网关 Pod 的 TC 重定向直通目标。
// 直接以 EIP 本身指定的 ExternalSubnet 为准精准定位外网网卡。
func (c *Controller) getNatGwTCRedirectTarget(pod *corev1.Pod, eip *kubeovnv1.IptablesEIP) (TCRedirectTarget, error) {
	return c.getNatGwTCRedirectTargetInternal(pod, eip, netlink.LinkByName, netlink.LinkByAlias)
}

func (c *Controller) getNatGwTCRedirectTargetInternal(pod *corev1.Pod, eip *kubeovnv1.IptablesEIP, lookup, lookupByAlias func(string) (netlink.Link, error)) (TCRedirectTarget, error) {
	if eip.Spec.ExternalSubnet == "" {
		return TCRedirectTarget{}, fmt.Errorf("iptables-eip %s has empty externalSubnet", eip.Name)
	}
	subnet, err := c.subnetsLister.Get(eip.Spec.ExternalSubnet)
	if err != nil {
		return TCRedirectTarget{}, fmt.Errorf("failed to get external subnet %s for EIP %s: %w", eip.Spec.ExternalSubnet, eip.Name, err)
	}
	return natGwTCRedirectTarget(pod, subnet, lookup, lookupByAlias)
}

// TC Ingress 接收网卡与外网子网的 macvlan 父设备可以不是同一个设备。
// 通过后者进行直通路由并精准重定向到 Pod 的真实硬件 MAC 地址。
func natGwTCRedirectTarget(pod *corev1.Pod, subnet *kubeovnv1.Subnet, lookup, lookupByAlias func(string) (netlink.Link, error)) (TCRedirectTarget, error) {
	if pod == nil {
		return TCRedirectTarget{}, errors.New("NAT gateway pod is missing")
	}
	if util.IsNatGwRoutedVethMode(pod.Annotations) {
		return natGwRoutedVethTCRedirectTarget(pod, lookupByAlias)
	}
	nadName, nadNamespace, ok := util.GetNadBySubnetProvider(subnet.Spec.Provider)
	if !ok {
		return TCRedirectTarget{}, fmt.Errorf("subnet %s provider %q is not a valid NAD format (<name>.<namespace>)", subnet.Name, subnet.Spec.Provider)
	}
	expectedNetName := nadNamespace + "/" + nadName

	master := subnet.Annotations[util.NadMacvlanMasterAnnotation]
	if master == "" {
		if !util.IsOvnProvider(subnet.Spec.Provider) {
			return TCRedirectTarget{}, fmt.Errorf("subnet %s provider %q does not support TC redirect: expected macvlan or OVS veth-pair", subnet.Name, subnet.Spec.Provider)
		}
		return natGwVethPairTCRedirectTarget(pod, subnet.Spec.Provider, expectedNetName, lookupByAlias)
	}

	statuses, err := nadutils.GetNetworkStatus(pod)
	if err != nil {
		return TCRedirectTarget{}, fmt.Errorf("failed to get network status for Pod %s/%s: %w", pod.Namespace, pod.Name, err)
	}
	name, err := util.GenMacvlanIfaceName(master)
	if err != nil {
		return TCRedirectTarget{}, err
	}
	link, err := lookup(name)
	if err != nil {
		return TCRedirectTarget{}, err
	}
	macvlan, ok := link.(*netlink.Macvlan)
	if !ok || macvlan.Mode != netlink.MACVLAN_MODE_BRIDGE {
		return TCRedirectTarget{}, fmt.Errorf("interface %s is not a bridge-mode macvlan", name)
	}
	for _, status := range statuses {
		if status.Name != expectedNetName {
			continue
		}
		gwNet1Mac, err := net.ParseMAC(status.Mac)
		if err != nil {
			return TCRedirectTarget{}, fmt.Errorf("invalid MAC for network %s: %w", status.Name, err)
		}
		gwRedirectTarget := TCRedirectTarget{TargetIfindex: macvlan.Index, ParentIfindex: macvlan.ParentIndex, TargetMAC: gwNet1Mac}
		if !validTCRedirectTarget(gwRedirectTarget) {
			return TCRedirectTarget{}, fmt.Errorf("invalid target for Pod %s/%s", pod.Namespace, pod.Name)
		}
		return gwRedirectTarget, nil
	}
	return TCRedirectTarget{}, fmt.Errorf("pod %s/%s has no network status for %s", pod.Namespace, pod.Name, expectedNetName)
}

// OVS veth-pair 只通过 CNI 写入宿主端 veth 的 ifalias 定位，不依赖 Pod IP 或宿主机路由。
func natGwVethPairTCRedirectTarget(pod *corev1.Pod, provider, networkName string, lookupByAlias func(string) (netlink.Link, error)) (TCRedirectTarget, error) {
	if pod.UID == "" {
		return TCRedirectTarget{}, fmt.Errorf("pod %s/%s has no UID for veth-pair network %s", pod.Namespace, pod.Name, networkName)
	}

	// 没有 Multus network-status 时，默认使用 net1 和 Kube-OVN 分配的 MAC。
	ifName := "net1"
	mac := pod.Annotations[fmt.Sprintf(util.MacAddressAnnotationTemplate, provider)]
	if statuses, err := nadutils.GetNetworkStatus(pod); err == nil {
		for _, status := range statuses {
			if status.Name != networkName {
				continue
			}
			if status.Interface != "" {
				ifName = status.Interface
			}
			if status.Mac != "" {
				mac = status.Mac
			}
			break
		}
	}
	podMAC, err := net.ParseMAC(mac)
	if err != nil {
		return TCRedirectTarget{}, fmt.Errorf("invalid MAC for pod %s/%s on network %s: %w", pod.Namespace, pod.Name, networkName, err)
	}

	alias := util.GenNatGwHostVethAlias(string(pod.UID), ifName)
	link, err := lookupByAlias(alias)
	if err != nil {
		return TCRedirectTarget{}, fmt.Errorf("failed to locate host veth by alias %q for pod %s/%s (%s): %w", alias, pod.Namespace, pod.Name, networkName, err)
	}
	veth, ok := link.(*netlink.Veth)
	if !ok {
		return TCRedirectTarget{}, fmt.Errorf("link with alias %q for pod %s/%s (%s) is not a veth device", alias, pod.Namespace, pod.Name, networkName)
	}
	target := TCRedirectTarget{TargetIfindex: veth.Index, TargetMAC: podMAC}
	if !validTCRedirectTarget(target) {
		return TCRedirectTarget{}, fmt.Errorf("invalid veth-pair target for pod %s/%s (%s) with alias %q", pod.Namespace, pod.Name, networkName, alias)
	}
	return target, nil
}

// natGwRoutedVethTCRedirectTarget resolves the TC redirect target for a routed-veth NAT
// gateway pod. It locates the pod's net1 MAC from Multus network-status and the host veth
// by the Pod-UID-scoped ifalias written by the node agent after host routes are ready.
func natGwRoutedVethTCRedirectTarget(pod *corev1.Pod, lookupByAlias func(string) (netlink.Link, error)) (TCRedirectTarget, error) {
	if pod.UID == "" {
		return TCRedirectTarget{}, fmt.Errorf("pod %s/%s has no UID for routed-veth target", pod.Namespace, pod.Name)
	}

	statuses, err := nadutils.GetNetworkStatus(pod)
	if err != nil {
		return TCRedirectTarget{}, fmt.Errorf("failed to get network status for Pod %s/%s: %w", pod.Namespace, pod.Name, err)
	}

	var net1MAC string
	for _, status := range statuses {
		if status.Interface == util.NatGwExternalInterface {
			net1MAC = status.Mac
			break
		}
	}
	if net1MAC == "" {
		return TCRedirectTarget{}, fmt.Errorf("pod %s/%s has no MAC for interface %s in network-status", pod.Namespace, pod.Name, util.NatGwExternalInterface)
	}
	podMAC, err := net.ParseMAC(net1MAC)
	if err != nil {
		return TCRedirectTarget{}, fmt.Errorf("invalid MAC %q for pod %s/%s interface %s: %w", net1MAC, pod.Namespace, pod.Name, util.NatGwExternalInterface, err)
	}

	alias := util.GenNatGwHostVethAlias(string(pod.UID), util.NatGwExternalInterface)
	link, err := lookupByAlias(alias)
	if err != nil {
		return TCRedirectTarget{}, fmt.Errorf("failed to locate host veth by alias %q for pod %s/%s: %w", alias, pod.Namespace, pod.Name, err)
	}
	veth, ok := link.(*netlink.Veth)
	if !ok {
		return TCRedirectTarget{}, fmt.Errorf("link with alias %q for pod %s/%s is not a veth device", alias, pod.Namespace, pod.Name)
	}
	target := TCRedirectTarget{TargetIfindex: veth.Index, TargetMAC: podMAC}
	if !validTCRedirectTarget(target) {
		return TCRedirectTarget{}, fmt.Errorf("invalid routed-veth target for pod %s/%s with alias %q", pod.Namespace, pod.Name, alias)
	}
	return target, nil
}
