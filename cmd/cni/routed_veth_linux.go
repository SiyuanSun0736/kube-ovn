package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"net"
	"net/netip"

	"github.com/containernetworking/cni/pkg/skel"
	"github.com/containernetworking/cni/pkg/types"
	current "github.com/containernetworking/cni/pkg/types/100"
	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/vishvananda/netlink"
	"k8s.io/klog/v2"

	"github.com/kubeovn/kube-ovn/pkg/netconf"
)

// The host interface reserves the /30. LinkAdd is exclusive even for concurrent sandboxes.
// The alias identifies the attachment, so a late DEL cannot reclaim its successor.
func routedIdentity(prefix netip.Prefix, network string, args *skel.CmdArgs) (string, string) {
	ip := prefix.Addr().As4()
	owner := sha256.Sum256([]byte(network + "\x00" + args.ContainerID + "\x00" + args.IfName))
	return fmt.Sprintf("korv%x", ip), fmt.Sprintf("kube-ovn:routed:%x", owner)
}

func routedAttachmentPrefix(args *skel.CmdArgs, conf *netconf.NetConf) (netip.Prefix, error) {
	if conf.RoutedVeth.PoolCIDR == "" {
		return conf.RoutedPrefix()
	}
	pod, err := parseValueFromArgs("K8S_POD_NAME", args.Args)
	if err != nil {
		return netip.Prefix{}, err
	}
	return conf.RoutedPodPrefix(pod)
}

func deleteRoutedVeth(args *skel.CmdArgs, conf *netconf.NetConf) error {
	prefix, err := routedAttachmentPrefix(args, conf)
	if err != nil {
		return err
	}
	name, alias := routedIdentity(prefix, conf.Name, args)
	link, err := netlink.LinkByName(name)
	if errors.As(err, new(netlink.LinkNotFoundError)) {
		return nil
	}
	if err != nil {
		return err
	}
	if link.Type() != "veth" || link.Attrs().Alias != alias {
		return nil
	}
	return netlink.LinkDel(link)
}

func cmdCheck(args *skel.CmdArgs) error {
	conf, _, err := loadNetConf(args.StdinData)
	if err != nil {
		return err
	}
	if conf.RoutedVeth == nil {
		return nil
	}
	_, err = routedVethResult(args, conf, false)
	return err
}

func routedVethResult(args *skel.CmdArgs, conf *netconf.NetConf, add bool) (*current.Result, error) {
	prefix, err := routedAttachmentPrefix(args, conf)
	if err != nil {
		return nil, err
	}
	if args.IfName == "eth0" || args.IfName == "lo" {
		return nil, fmt.Errorf("routed veth requires a secondary interface, got %s", args.IfName)
	}
	sandbox, err := ns.GetNS(args.Netns)
	if err != nil {
		return nil, err
	}
	defer sandbox.Close()
	name, alias := routedIdentity(prefix, conf.Name, args)
	mtu := conf.RoutedVeth.MTU
	if mtu == 0 {
		mtu = 1500
	}
	link, err := netlink.LinkByName(name)
	create := add && errors.As(err, new(netlink.LinkNotFoundError))
	if create {
		attrs := netlink.NewLinkAttrs()
		attrs.Name = name
		attrs.MTU = mtu
		pair := netlink.NewVeth(attrs)
		pair.PeerName = args.IfName
		fd := sandbox.Fd()
		if fd > math.MaxInt {
			return nil, fmt.Errorf("invalid namespace fd for %s", args.Netns)
		}
		pair.PeerNamespace = netlink.NsFd(fd)
		pair.PeerMTU = uint32(mtu) // #nosec G115 -- RoutedPrefix validated the MTU.
		if err = netlink.LinkAdd(pair); err != nil {
			return nil, fmt.Errorf("create %s for sandbox %s: %w", name, args.ContainerID, err)
		}
		link, err = netlink.LinkByName(name)
		if err == nil {
			if err = netlink.LinkSetAlias(link, alias); err != nil {
				if cleanupErr := netlink.LinkDel(link); cleanupErr != nil {
					klog.Errorf("rollback newly created routed veth %s for sandbox %s: %v", name, args.ContainerID, cleanupErr)
				}
				return nil, fmt.Errorf("set owner for %s: %w", name, err)
			}
			link.Attrs().Alias = alias
		}
	}
	if err != nil {
		return nil, err
	}
	if link.Type() != "veth" || link.Attrs().Alias != alias || link.Attrs().MasterIndex != 0 {
		return nil, fmt.Errorf("transport %s (%s) is occupied or attached to a master", prefix, name)
	}
	result, err := configureRoutedPair(sandbox, args.IfName, link, prefix, mtu, create)
	if err != nil && create {
		if cleanupErr := netlink.LinkDel(link); cleanupErr != nil {
			klog.Errorf("rollback routed veth %s, subnet %s, sandbox %s: %v", name, prefix, args.ContainerID, cleanupErr)
		}
	}
	return result, err
}

func routedAddress(link netlink.Link, addr *net.IPNet, mtu int, create bool) error {
	if create {
		if err := netlink.AddrAdd(link, &netlink.Addr{IPNet: addr}); err != nil {
			return err
		}
		return netlink.LinkSetUp(link)
	}
	if link.Attrs().MTU != mtu || link.Attrs().Flags&net.FlagUp == 0 {
		return fmt.Errorf("routed interface %s: expected UP and MTU %d", link.Attrs().Name, mtu)
	}
	addresses, err := netlink.AddrList(link, netlink.FAMILY_V4)
	if err != nil {
		return err
	}
	for _, a := range addresses {
		if a.IPNet.String() == addr.String() {
			return nil
		}
	}
	return fmt.Errorf("routed interface %s missing %s", link.Attrs().Name, addr)
}

func configureRoutedPair(sandbox ns.NetNS, ifName string, host netlink.Link, prefix netip.Prefix, mtu int, create bool) (*current.Result, error) {
	gw := prefix.Addr().Next()
	mask := net.CIDRMask(prefix.Bits(), 32)
	hostAddr := net.IPNet{IP: gw.AsSlice(), Mask: mask}
	podAddr := net.IPNet{IP: gw.Next().AsSlice(), Mask: mask}
	if err := routedAddress(host, &hostAddr, mtu, create); err != nil {
		return nil, err
	}
	hostAttrs := host.Attrs()
	var podMAC string
	err := sandbox.Do(func(_ ns.NetNS) error {
		link, err := netlink.LinkByName(ifName)
		if err != nil {
			return err
		}
		if link.Type() != "veth" || link.Attrs().ParentIndex != hostAttrs.Index || hostAttrs.ParentIndex != link.Attrs().Index {
			return fmt.Errorf("%s in %s is not the peer of %s", ifName, sandbox.Path(), hostAttrs.Name)
		}
		podMAC = link.Attrs().HardwareAddr.String()
		if err = routedAddress(link, &podAddr, mtu, create); err != nil {
			return err
		}
		if create {
			return netlink.RouteAdd(&netlink.Route{LinkIndex: link.Attrs().Index, Gw: hostAddr.IP})
		}
		routes, err := netlink.RouteList(link, netlink.FAMILY_V4)
		if err != nil {
			return err
		}
		for _, route := range routes {
			if (route.Dst == nil || route.Dst.String() == "0.0.0.0/0") && route.Gw.Equal(hostAddr.IP) {
				return nil
			}
		}
		return fmt.Errorf("missing default via %s dev %s", gw, ifName)
	})
	if err != nil {
		return nil, err
	}
	return &current.Result{
		CNIVersion: current.ImplementedSpecVersion,
		Interfaces: []*current.Interface{
			{Name: hostAttrs.Name, Mac: hostAttrs.HardwareAddr.String(), Mtu: mtu},
			{Name: ifName, Mac: podMAC, Mtu: mtu, Sandbox: sandbox.Path()},
		},
		IPs:    []*current.IPConfig{{Address: podAddr, Gateway: hostAddr.IP, Interface: current.Int(1)}},
		Routes: []*types.Route{{Dst: net.IPNet{IP: net.IPv4zero.To4(), Mask: net.CIDRMask(0, 32)}, GW: hostAddr.IP}},
	}, nil
}
