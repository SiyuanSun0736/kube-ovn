package speaker

import (
	"fmt"
	"net"

	core "k8s.io/api/core/v1"
	"k8s.io/klog/v2"

	ovn "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func (c *Controller) haGateway(e *ovn.IptablesEIP) *ovn.VpcNatGateway {
	if c.natgatewayLister != nil {
		if g, err := c.natgatewayLister.Get(e.Spec.NatGwDp); err == nil && (g.Spec.Replicas == 2 || g.Status.HA != nil) {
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
		if m.Instance == "" || m.Node != c.config.NodeName {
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

func (c *Controller) reconcileLocalHAEIP(g *ovn.VpcNatGateway, e *ovn.IptablesEIP) error {
	ip := e.Spec.V4ip
	if ip == "" {
		return nil
	}
	p := c.localHAMember(g, e)
	if p != nil {
		target, err := c.haRedirectTarget(p, e)
		if err == nil && validTCRedirectTarget(target) {
			if err = c.tcManager.Attach(c.config.TcBpfInterface); err == nil {
				err = c.tcManager.AddEIP(net.ParseIP(ip), target)
			}
			if err == nil {
				announced, err := c.routeAnnounced(ip)
				if err != nil {
					return err
				}
				if !announced {
					if err := c.addRoute(ip); err != nil {
						return err
					}
				}
				if g.Spec.Replicas != 2 && p.Name == util.GenNatGwPodName(g.Name) {
					token := util.NatGatewayServingToken(g, p, g.Status.HA)
					if p.Annotations[util.NatGatewayServingAck] != token {
						return util.PatchAnnotations(c.config.KubeClient.CoreV1().Pods(p.Namespace), p.Name, util.KVPatch{util.NatGatewayServingAck: token})
					}
				}
				return nil
			}
		}
		klog.Errorf("HA gateway %s EIP %s pod %s/%s: no usable TC target (%v), withdrawing", g.Name, e.Name, p.Namespace, p.Name, err)
	}
	announced, err := c.routeAnnounced(ip)
	if err != nil {
		return err
	}
	if announced {
		if err = c.delRoute(ip); err != nil {
			return err
		}
	}
	if c.config.EnableTcBpfRedirect {
		if err = c.tcManager.DeleteEIP(net.ParseIP(ip)); err != nil {
			return err
		}
	}
	h := g.Status.HA
	if h == nil || !h.Draining || h.EIP != e.Name {
		return nil
	}
	ns := g.Spec.Namespace
	if ns == "" {
		ns = c.config.VpcNatGwNamespace
	}
	q, err := c.gwPodsLister.Pods(ns).Get(util.GenNatGwName(g.Name) + "-1")
	if err != nil || q.Spec.NodeName != c.config.NodeName {
		return nil
	}
	token := util.NatGatewayDrainToken(g, q)
	if q.Annotations[util.NatGatewayDrainAck] == token {
		return nil
	}
	return util.PatchAnnotations(c.config.KubeClient.CoreV1().Pods(ns), q.Name, util.KVPatch{util.NatGatewayDrainAck: token})
}
