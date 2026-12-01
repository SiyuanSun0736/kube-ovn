package speaker

import (
	"fmt"
	"net"
	"time"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/klog/v2"

	ovn "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func (c *Controller) haGateway(e *ovn.IptablesEIP) *ovn.VpcNatGateway {
	if c.natgatewayLister != nil {
		if g, err := c.natgatewayLister.Get(e.Spec.NatGwDp); err == nil && g.Status.HA != nil {
			return g
		}
	}
	return nil
}

func (c *Controller) localHAMember(g *ovn.VpcNatGateway, e *ovn.IptablesEIP) *core.Pod {
	h := g.Status.HA
	if !c.config.EnableTcBpfRedirect || g.DeletionTimestamp != nil || e.DeletionTimestamp != nil || h == nil || e.Annotations[util.BgpAnnotation] != "true" || h.EIP != e.Name || h.IP == "" || h.IP != e.Spec.V4ip || h.EIPUID != string(e.UID) || h.Mapping == "" {
		return nil
	}
	ns := g.Spec.Namespace
	if ns == "" {
		ns = c.config.VpcNatGwNamespace
	}
	for i, m := range []ovn.NatGatewayMember{h.Primary, h.Secondary} {
		if m.Instance == "" || m.Node != c.config.NodeName || (i == 1 && m.Veth == 0) {
			continue
		}
		p, err := c.gwPodsLister.Pods(ns).Get(fmt.Sprintf("%s-%d", util.GenNatGwName(g.Name), i))
		if err == nil && p.Spec.NodeName == m.Node && util.NatGatewayMemberInstance(g.Name, p) == m.Instance {
			return p
		}
	}
	return nil
}

func (c *Controller) haRedirectTarget(p *core.Pod, e *ovn.IptablesEIP) (TCRedirectTarget, error) {
	member := p.DeepCopy()
	if member.Annotations == nil {
		member.Annotations = map[string]string{}
	}
	member.Annotations[util.NatGatewayHAInterfaceOnly] = "true"
	return c.getNatGwTCRedirectTarget(member, e)
}

func (c *Controller) patchHAPodAck(p *core.Pod, key, value string) error {
	if p.Annotations[key] == value {
		return nil
	}
	if value == "" {
		return util.PatchAnnotations(c.config.KubeClient.CoreV1().Pods(p.Namespace), p.Name, util.KVPatch{key: nil})
	}
	return util.PatchAnnotations(c.config.KubeClient.CoreV1().Pods(p.Namespace), p.Name, util.KVPatch{key: value})
}

func (c *Controller) prepareHAGuards(g *ovn.VpcNatGateway, e *ovn.IptablesEIP) {
	if !c.config.EnableTcBpfRedirect || g.Status.HA == nil || e.DeletionTimestamp != nil ||
		util.GetExternalNetwork(e.Spec.ExternalSubnet) != util.GetNatGwExternalNetwork(g.Spec.ExternalSubnets) {
		return
	}
	ns := g.Spec.Namespace
	if ns == "" {
		ns = c.config.VpcNatGwNamespace
	}
	for ordinal := range 2 {
		if ordinal == 0 && !g.Status.HA.Routed {
			continue
		}
		p, err := c.gwPodsLister.Pods(ns).Get(fmt.Sprintf("%s-%d", util.GenNatGwName(g.Name), ordinal))
		if err != nil || p.Spec.NodeName != c.config.NodeName || util.NatGatewayMemberInstance(g.Name, p) == "" {
			continue
		}
		target, err := c.haRedirectTarget(p, e)
		if err == nil && e.Spec.V4ip != "" {
			err = checkHAProxyARP(net.ParseIP(e.Spec.V4ip))
		}
		if err == nil {
			err = c.reconcileHARPGuard(p, target.TargetIfindex, true)
		}
		if err != nil {
			klog.Errorf("HA gateway %s EIP %s Pod %s/%s ARP guard: %v", g.Name, e.Name, p.Namespace, p.Name, err)
			if err := c.patchHAPodAck(p, util.NatGatewayHAARPGuard, ""); err != nil {
				klog.Errorf("HA gateway %s Pod %s/%s revoke ARP guard: %v", g.Name, p.Namespace, p.Name, err)
			}
		}
	}
}

func (c *Controller) haServingTarget(g *ovn.VpcNatGateway, p *core.Pod, e *ovn.IptablesEIP) (TCRedirectTarget, error) {
	target, err := c.haRedirectTarget(p, e)
	if err != nil {
		return target, err
	}
	m := g.Status.HA.Primary
	if p.Name != util.GenNatGwPodName(g.Name) {
		m = g.Status.HA.Secondary
	}
	if m.Veth != 0 {
		if m.Veth != target.TargetIfindex || m.Veth != util.NatGatewayGuardIndex(p, time.Now()) {
			return TCRedirectTarget{}, fmt.Errorf("pod %s/%s has no ARP guard for current veth %d", p.Namespace, p.Name, target.TargetIfindex)
		}
		if err := checkHAProxyARP(net.ParseIP(e.Spec.V4ip)); err != nil {
			return TCRedirectTarget{}, err
		}
	}
	return target, nil
}

func (c *Controller) clearPrimaryHAGuards() {
	gateways, err := c.natgatewayLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("list NAT gateways for ARP guard cleanup on node %s: %v", c.config.NodeName, err)
		return
	}
	for _, g := range gateways {
		if g.Spec.Replicas == 2 || g.Status.HA != nil {
			continue
		}
		ns := g.Spec.Namespace
		if ns == "" {
			ns = c.config.VpcNatGwNamespace
		}
		p, err := c.gwPodsLister.Pods(ns).Get(util.GenNatGwPodName(g.Name))
		if err != nil || p.Spec.NodeName != c.config.NodeName || p.Annotations[util.NatGatewayHAARPGuard] == "" {
			continue
		}
		e := &ovn.IptablesEIP{Spec: ovn.IptablesEIPSpec{ExternalSubnet: util.GetNatGwExternalNetwork(g.Spec.ExternalSubnets)}}
		target, err := c.haRedirectTarget(p, e)
		if err == nil {
			err = c.reconcileHARPGuard(p, target.TargetIfindex, false)
		}
		if err != nil {
			klog.Errorf("HA gateway %s Pod %s/%s remove ARP guard: %v", g.Name, p.Namespace, p.Name, err)
		}
	}
}

// reconcileLocalHAEIP returns whether the full sync should retain the route and
// TC entry. A working TC entry is retained while BGP or the status write retries.
func (c *Controller) reconcileLocalHAEIP(g *ovn.VpcNatGateway, e *ovn.IptablesEIP, fullSync bool) (bool, error) {
	ip := e.Spec.V4ip
	if ip == "" {
		return false, nil
	}
	p := c.localHAMember(g, e)
	draining := c.localHADrainingPod(g, e)
	if fullSync && p == nil && draining == nil {
		// The full sync already removes stale routes and TC entries for remote members.
		return false, nil
	}
	if p != nil {
		target, err := c.haServingTarget(g, p, e)
		if err == nil {
			if validTCRedirectTarget(target) {
				err = c.tcManager.AddEIP(net.ParseIP(ip), target)
			} else {
				err = fmt.Errorf("invalid TC redirect target %+v", target)
			}
		}
		if err == nil {
			announced, err := c.routeAnnounced(ip)
			if err != nil {
				return true, err
			}
			if !announced {
				if err := c.addRoute(ip); err != nil {
					return true, err
				}
				// With no eligible peers, addRoute can succeed without installing a path.
				announced, err = c.routeAnnounced(ip)
				if err != nil {
					return true, err
				}
				if !announced {
					return true, c.patchHAPodAck(p, util.NatGatewayServingAck, "")
				}
			}
			return true, c.patchHAPodAck(p, util.NatGatewayServingAck, util.NatGatewayServingToken(g, p, g.Status.HA))
		}
		klog.Errorf("HA gateway %s EIP %s pod %s/%s has no usable TC target: %v", g.Name, e.Name, p.Namespace, p.Name, err)
	}
	announced, err := c.routeAnnounced(ip)
	if err != nil {
		return false, err
	}
	if announced {
		if err := c.delRoute(ip); err != nil {
			return false, err
		}
	}
	if c.config.EnableTcBpfRedirect {
		if err := c.tcManager.DeleteEIP(net.ParseIP(ip)); err != nil {
			return false, err
		}
	}
	if p != nil {
		if err := c.patchHAPodAck(p, util.NatGatewayServingAck, ""); err != nil {
			return false, err
		}
	}
	if draining != nil {
		return false, c.patchHAPodAck(draining, util.NatGatewayDrainAck, util.NatGatewayDrainToken(g, draining))
	}
	return false, nil
}

func (c *Controller) localHADrainingPod(g *ovn.VpcNatGateway, e *ovn.IptablesEIP) *core.Pod {
	h := g.Status.HA
	if h == nil || !h.Draining || h.EIP != e.Name {
		return nil
	}
	ns := g.Spec.Namespace
	if ns == "" {
		ns = c.config.VpcNatGwNamespace
	}
	p, err := c.gwPodsLister.Pods(ns).Get(util.GenNatGwName(g.Name) + "-1")
	if err != nil || p.Spec.NodeName != c.config.NodeName {
		return nil
	}
	return p
}
