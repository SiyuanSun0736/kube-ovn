package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	ovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func (c *Controller) enqueueMirrorDependency(obj any) {
	if t, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = t.Obj
	}
	var name string
	switch v := obj.(type) {
	case *ovnv1.IptablesEIP:
		c.enqueueAddOrUpdateVpcNatGwByName(v.Spec.StatelessMirrorGateway, "mirror EIP")
		return
	case *ovnv1.IptablesFIPRule:
		name = v.Spec.EIP
	case *ovnv1.IptablesDnatRule:
		name = v.Spec.EIP
	case *ovnv1.IptablesSnatRule:
		name = v.Spec.EIP
	}
	if name != "" {
		if e, err := c.iptablesEipsLister.Get(name); err == nil {
			c.enqueueAddOrUpdateVpcNatGwByName(e.Spec.StatelessMirrorGateway, "mirror rules")
		}
	}
}

func (c *Controller) resyncStatelessMirrors() {
	gws, err := c.vpcNatGatewayLister.List(labels.Everything())
	if err != nil {
		klog.Errorf("list NAT gateways for stateless mirror reconciliation: %v", err)
		return
	}
	for _, gw := range gws {
		if gw.DeletionTimestamp == nil && (gw.Spec.StatelessMirrorEIP != "" || gw.Status.MirrorBinding != "" || gw.Status.PrimaryBinding != "") {
			c.enqueueAddOrUpdateVpcNatGwByName(gw.Name, "mirror resync")
			c.enqueueSNATShardVpc(gw)
		}
	}
}

// Mirror exactly one exclusive north/south mapping. Never announce a partial EIP (e.g.
// a DNAT port while another port on that address still requires a stateful Service).
func (c *Controller) mirrorRule(e *ovnv1.IptablesEIP, target string) ([]string, error) {
	fs, err := c.iptablesFipsLister.List(labels.Everything())
	if err != nil {
		return nil, err
	}
	ds, err := c.iptablesDnatRulesLister.List(labels.Everything())
	if err != nil {
		return nil, err
	}
	ss, err := c.iptablesSnatRulesLister.List(labels.Everything())
	if err != nil {
		return nil, err
	}
	var rule []string
	for _, s := range ss {
		if s.Spec.EIP == e.Name || s.Status.V4ip == e.Status.IP {
			return nil, nil
		}
	}
	for _, f := range fs {
		if f.Status.NatGwDp == target {
			return nil, nil
		}
		if f.Spec.EIP != e.Name && f.Status.V4ip != e.Status.IP {
			continue
		}
		if rule != nil || f.DeletionTimestamp != nil || f.Spec.EIP != e.Name || !f.Status.Ready || f.Status.NatGwDp != e.Spec.NatGwDp || f.Status.V4ip != e.Status.IP || f.Status.InternalIP != f.Spec.InternalIP || f.Labels[util.EipUIDLabel] != string(e.UID) {
			return nil, nil
		}
		rule = []string{"fip", e.Status.IP, f.Spec.InternalIP}
	}
	for _, d := range ds {
		if d.Status.NatGwDp == target {
			return nil, nil
		}
		if d.Spec.EIP != e.Name && d.Status.V4ip != e.Status.IP {
			continue
		}
		if rule != nil || d.DeletionTimestamp != nil || d.Spec.EIP != e.Name || d.Spec.Type == ovnv1.DnatRuleTypeShare || d.Spec.ClusterIP != "" || d.Spec.SessionAffinity != "" || !d.Status.Ready || d.Status.NatGwDp != e.Spec.NatGwDp || d.Status.V4ip != e.Status.IP || d.Status.InternalIP != d.Spec.InternalIP || d.Status.InternalPort != d.Spec.InternalPort || d.Status.ExternalPort != d.Spec.ExternalPort || !strings.EqualFold(d.Status.Protocol, d.Spec.Protocol) || d.Labels[util.EipUIDLabel] != string(e.UID) {
			return nil, nil
		}
		rule = []string{"dnat", e.Status.IP, d.Spec.InternalIP, strings.ToLower(d.Status.Protocol), d.Status.ExternalPort, d.Status.InternalPort}
	}
	return rule, nil
}

func (c *Controller) desiredMirror(gw *ovnv1.VpcNatGateway) (*ovnv1.IptablesEIP, []string, error) {
	if gw.Spec.StatelessMirrorEIP == "" || gw.Spec.DataplaneMode != util.NatDataplaneModeStatelessNft || gw.Spec.BgpSpeaker.Enabled {
		return nil, nil, nil
	}
	e, err := c.iptablesEipsLister.Get(gw.Spec.StatelessMirrorEIP)
	if apierrors.IsNotFound(err) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if e.Spec.StatelessMirrorGateway != gw.Name || e.Spec.NatGwDp == gw.Name || e.DeletionTimestamp != nil || !e.Status.Ready || e.Spec.V6ip != "" || e.Status.IP == "" || e.Status.IP != e.Spec.V4ip || e.Spec.QoSPolicy != "" || e.Annotations[util.BgpAnnotation] != "true" {
		return nil, nil, nil
	}
	src, err := c.vpcNatGatewayLister.Get(e.Spec.NatGwDp)
	if apierrors.IsNotFound(err) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if src.DeletionTimestamp != nil || src.Spec.DataplaneMode != util.NatDataplaneModeStatelessNft || src.Spec.BgpSpeaker.Enabled || src.Spec.Vpc != gw.Spec.Vpc || src.Spec.Subnet != gw.Spec.Subnet || c.natGwNamespace(src) != c.natGwNamespace(gw) || util.GetNatGwExternalNetwork(src.Spec.ExternalSubnets) != e.Spec.ExternalSubnet || util.GetNatGwExternalNetwork(gw.Spec.ExternalSubnets) != e.Spec.ExternalSubnet {
		return nil, nil, nil
	}
	sub, err := c.subnetsLister.Get(e.Spec.ExternalSubnet)
	if apierrors.IsNotFound(err) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if sub.Spec.Vlan == "" || !strings.HasSuffix(sub.Spec.Provider, ".ovn") {
		return nil, nil, nil
	}
	rule, err := c.mirrorRule(e, gw.Name)
	return e, rule, err
}

func (c *Controller) mirrorBinding(gw *ovnv1.VpcNatGateway, binding, primary string) error {
	if binding == gw.Status.MirrorBinding && primary == gw.Status.PrimaryBinding {
		return nil
	}
	body, err := json.Marshal(map[string]any{"metadata": map[string]string{"resourceVersion": gw.ResourceVersion}, "status": map[string]string{"mirrorBinding": binding, "primaryBinding": primary}})
	if err != nil {
		return err
	}
	_, err = c.config.KubeOvnClient.KubeovnV1().VpcNatGateways().Patch(context.Background(), gw.Name, types.MergePatchType, body, metav1.PatchOptions{}, "status")
	return err
}

func (c *Controller) syncStatelessMirror(gw *ovnv1.VpcNatGateway, pod *corev1.Pod) error {
	e, rule, err := c.desiredMirror(gw)
	if err != nil {
		return err
	}
	primary := ""
	if len(rule) > 0 {
		p, err := c.podsLister.Pods(c.natGwNamespace(gw)).Get(util.GenNatGwPodName(e.Spec.NatGwDp))
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		if err == nil && snatPodReady(p) && util.NatGatewayInstance(p) != "" {
			exec := c.execRulesInPod
			if exec == nil {
				exec = c.execNatGwRules
			}
			if err := exec(p, "stateless-primary-check", rule); err == nil {
				primary = mirrorAck(e, p, rule)
			} else {
				klog.Errorf("check primary Pod %s/%s EIP %s rules: %v", p.Namespace, p.Name, e.Name, err)
			}
		}
	}
	if pod == nil || !snatPodReady(pod) || util.NatGatewayInstance(pod) == "" {
		binding := ""
		if gw.Status.MirrorBinding != "" {
			binding = "pending"
		}
		return c.mirrorBinding(gw, binding, primary)
	}
	// Replacing the table is atomic. A clear operation never touches the primary NAT table.
	exec := c.execRulesInPod
	if exec == nil {
		exec = c.execNatGwRules
	}
	binding := ""
	if len(rule) > 0 {
		binding = mirrorAck(e, pod, rule)
	}
	if binding != "" && gw.Status.MirrorBinding != binding && gw.Status.MirrorBinding != "pending" {
		if err := c.mirrorBinding(gw, "pending", primary); err != nil {
			return err
		}
		return nil
	}
	if err = exec(pod, "stateless-mirror-set", rule); err != nil {
		klog.Errorf("program stateless mirror gateway %s pod %s/%s EIP %s: %v", gw.Name, pod.Namespace, pod.Name, gw.Spec.StatelessMirrorEIP, err)
		// Keep a cleanup marker after an uncertain exec, never an acknowledgement.
		if patchErr := c.mirrorBinding(gw, "pending", primary); patchErr != nil {
			return patchErr
		}
		return err
	}
	return c.mirrorBinding(gw, binding, primary)
}

// Return traffic must not use generic SNAT ECMP: only gateways with the exact public
// mapping may reverse-translate this backend. A failed primary check must not starve the mirror.
func (c *Controller) statelessReturnHops(vpc *ovnv1.Vpc, name string, sessions map[string]string) ([]string, error) {
	e, err := c.iptablesEipsLister.Get(name)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if e.Spec.StatelessMirrorGateway == "" {
		return nil, nil
	}
	mirror, err := c.vpcNatGatewayLister.Get(e.Spec.StatelessMirrorGateway)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if mirror.Spec.Vpc != vpc.Name || mirror.Spec.StatelessMirrorEIP != name || mirror.DeletionTimestamp != nil {
		return nil, nil
	}
	_, rule, err := c.desiredMirror(mirror)
	if err != nil || len(rule) == 0 {
		return nil, err
	}
	var hops []string
	for _, gwName := range []string{e.Spec.NatGwDp, mirror.Name} {
		gw, err := c.vpcNatGatewayLister.Get(gwName)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		p, err := c.podsLister.Pods(c.natGwNamespace(gw)).Get(util.GenNatGwPodName(gwName))
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !snatPodReady(p) || util.NatGatewayInstance(p) == "" {
			continue
		}
		addr, err := netip.ParseAddr(gw.Spec.LanIP)
		if err != nil || !addr.Is4() {
			continue
		}
		ack := mirror.Status.PrimaryBinding
		if gwName == mirror.Name {
			ack = mirror.Status.MirrorBinding
		}
		if ack != mirrorAck(e, p, rule) {
			continue
		}
		hop, err := c.bfdGatewayHop(vpc, gw, p, addr.String(), sessions)
		if err != nil {
			return nil, err
		}
		if hop != "" {
			hops = append(hops, hop)
		}
	}
	return hops, nil
}

func mirrorAck(e *ovnv1.IptablesEIP, p *corev1.Pod, rule []string) string {
	return fmt.Sprintf("%s %s %s %s", e.UID, e.Status.IP, util.NatGatewayInstance(p), strings.Join(rule, ","))
}
