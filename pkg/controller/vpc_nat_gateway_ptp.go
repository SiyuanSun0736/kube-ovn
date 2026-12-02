package controller

import (
	"encoding/json"
	"fmt"
	"strings"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	nadutils "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/utils"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/klog/v2"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

// Validate the delegate type, never its IPAM settings. Multus owns the entire attachment.
func (c *Controller) setPTPNetworks(gw *kubeovnv1.VpcNatGateway, annotations map[string]string, additional string) error {
	namespace := c.natGwNamespace(gw)
	name := gw.Spec.PTPNAD
	nad, err := c.netAttachLister.NetworkAttachmentDefinitions(namespace).Get(name)
	if err != nil {
		return fmt.Errorf("gateway %s: get PTP NAD %s/%s: %w", gw.Name, namespace, name, err)
	}
	var plugin struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal([]byte(nad.Spec.Config), &plugin); err != nil {
		return fmt.Errorf("gateway %s: read NAD %s/%s: %w", gw.Name, namespace, name, err)
	}
	if plugin.Type != "ptp" || nad.DeletionTimestamp != nil {
		return fmt.Errorf("gateway %s: expected live ptp NAD %s/%s (type %q)", gw.Name, namespace, name, plugin.Type)
	}
	attachments := []*nadv1.NetworkSelectionElement{{Name: name, Namespace: namespace, InterfaceRequest: "net1"}}
	if additional != "" {
		var extra []*nadv1.NetworkSelectionElement
		if strings.HasPrefix(strings.TrimSpace(additional), "[") {
			// Parse JSON directly: validate null elements before defaulting namespaces.
			if err := json.Unmarshal([]byte(additional), &extra); err != nil {
				return fmt.Errorf("gateway %s: parse additional networks: %w", gw.Name, err)
			}
		} else {
			extra, err = nadutils.ParseNetworkAnnotation(additional, namespace)
			if err != nil {
				return err
			}
		}
		for _, net := range extra {
			if net == nil || net.Name == "" {
				return fmt.Errorf("gateway %s: empty additional network selection", gw.Name)
			}
			if net.Namespace == "" {
				net.Namespace = namespace
			}
			if net.InterfaceRequest == "net1" || (net.Namespace == namespace && net.Name == name) || len(net.GatewayRequest) != 0 {
				return fmt.Errorf("gateway %s: additional network %s/%s conflicts with PTP net1 or its default route", gw.Name, net.Namespace, net.Name)
			}
			attachments = append(attachments, net)
		}
	}
	data, err := json.Marshal(attachments)
	if err != nil {
		return err
	}
	annotations[nadv1.NetworkAttachmentAnnot] = string(data)
	annotations[util.NatGwPTPNADAnnotation] = namespace + "/" + name
	return nil
}

// Re-read the gateway on add and redo, before allocating an EIP or publishing Ready.
// A deleted/recreated gateway can have the same name as the old EIP's datapath.
func (c *Controller) rejectPTPEIP(eip *kubeovnv1.IptablesEIP) error {
	gw, err := c.vpcNatGatewayLister.Get(eip.Spec.NatGwDp)
	if k8serrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if gw.Spec.PTPNAD == "" {
		return nil
	}
	if eip.Status.Ready {
		if err := c.patchEipStatus(eip.Name, "", "", "", false); err != nil {
			return err
		}
	}
	err = fmt.Errorf("EIP %s: gateway %s uses transport-only PTP NAD %s; EIP provisioning is unsupported", eip.Name, gw.Name, gw.Spec.PTPNAD)
	klog.Error(err)
	return err
}
