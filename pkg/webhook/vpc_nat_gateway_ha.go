package webhook

import (
	"context"
	"fmt"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	cli "sigs.k8s.io/controller-runtime/pkg/client"

	ovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func (v *ValidatingHook) validateHAObject(ctx context.Context, obj cli.Object) error {
	var gwName, eipName string
	switch o := obj.(type) {
	case *ovnv1.IptablesEIP:
		gwName = o.Spec.NatGwDp
	case *ovnv1.IptablesFIPRule:
		eipName = o.Spec.EIP
	case *ovnv1.IptablesDnatRule:
		eipName = o.Spec.EIP
		gwName = o.Labels[util.VpcNatGatewayNameLabel]
	case *ovnv1.IptablesSnatRule:
		eipName = o.Spec.EIP
	}
	if eipName != "" {
		var e ovnv1.IptablesEIP
		if err := v.cache.Get(ctx, cli.ObjectKey{Name: eipName}, &e); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}
		gwName = e.Spec.NatGwDp
	}
	if gwName == "" {
		return nil
	}
	var g ovnv1.VpcNatGateway
	if err := v.cache.Get(ctx, cli.ObjectKey{Name: gwName}, &g); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if g.Spec.Replicas != 2 && g.Status.HA == nil {
		return nil
	}
	return v.validateHAInventory(ctx, &g, obj)
}

func (v *ValidatingHook) validateHAInventory(ctx context.Context, g *ovnv1.VpcNatGateway, obj cli.Object) error {
	var sub ovnv1.Subnet
	if err := v.cache.Get(ctx, cli.ObjectKey{Name: util.GetNatGwExternalNetwork(g.Spec.ExternalSubnets)}, &sub); err != nil {
		return err
	}
	if sub.Spec.Vlan == "" || !strings.HasSuffix(sub.Spec.Provider, ".ovn") || sub.Annotations[util.NadMacvlanMasterAnnotation] != "" {
		return fmt.Errorf("gateway %s: HA requires an OVN external VLAN", g.Name)
	}
	var i util.NATGatewayInventory
	{
		var l ovnv1.IptablesEIPList
		if err := v.cache.List(ctx, &l); err != nil {
			return err
		}
		for n := range l.Items {
			i.EIPs = append(i.EIPs, &l.Items[n])
		}
		if o, ok := obj.(*ovnv1.IptablesEIP); ok {
			i.EIPs = slices.DeleteFunc(i.EIPs, func(prev *ovnv1.IptablesEIP) bool { return prev.Name == o.Name })
			i.EIPs = append(i.EIPs, o)
		}
	}
	{
		var l ovnv1.IptablesFIPRuleList
		if err := v.cache.List(ctx, &l); err != nil {
			return err
		}
		for n := range l.Items {
			i.FIPs = append(i.FIPs, &l.Items[n])
		}
		if o, ok := obj.(*ovnv1.IptablesFIPRule); ok {
			i.FIPs = slices.DeleteFunc(i.FIPs, func(prev *ovnv1.IptablesFIPRule) bool { return prev.Name == o.Name })
			i.FIPs = append(i.FIPs, o)
		}
	}
	{
		var l ovnv1.IptablesDnatRuleList
		if err := v.cache.List(ctx, &l); err != nil {
			return err
		}
		for n := range l.Items {
			i.DNATs = append(i.DNATs, &l.Items[n])
		}
		if o, ok := obj.(*ovnv1.IptablesDnatRule); ok {
			i.DNATs = slices.DeleteFunc(i.DNATs, func(prev *ovnv1.IptablesDnatRule) bool { return prev.Name == o.Name })
			i.DNATs = append(i.DNATs, o)
		}
	}
	{
		var l ovnv1.IptablesSnatRuleList
		if err := v.cache.List(ctx, &l); err != nil {
			return err
		}
		for n := range l.Items {
			i.SNATs = append(i.SNATs, &l.Items[n])
		}
		if o, ok := obj.(*ovnv1.IptablesSnatRule); ok {
			i.SNATs = slices.DeleteFunc(i.SNATs, func(prev *ovnv1.IptablesSnatRule) bool { return prev.Name == o.Name })
			i.SNATs = append(i.SNATs, o)
		}
	}
	_, _, err := i.Mapping(g)
	return err
}
