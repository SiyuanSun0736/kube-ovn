package controller

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/logging"
	multustypes "gopkg.in/k8snetworkplumbingwg/multus-cni.v4/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	"github.com/kubeovn/kube-ovn/pkg/util"
)

func (c *Controller) isNetAttachCRDInstalled() (bool, error) {
	return apiResourceExists(
		c.config.AttachNetClient.Discovery(),
		nadv1.SchemeGroupVersion.String(),
		util.ObjectKind[*nadv1.NetworkAttachmentDefinition](),
	)
}

// startNetAttachInformer starts the NAD informer and waits for cache sync.
func (c *Controller) startNetAttachInformer(ctx context.Context) {
	c.netAttachInformerFactory.Start(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), c.netAttachSynced) {
		util.LogFatalAndExit(nil, "failed to wait for network attachment cache to sync")
	}
	klog.Info("Network attachment informer cache synced")
}

// tryStartNetAttachInformer checks if NAD CRD is installed and starts the informer if so.
// Returns true if informer was started, false otherwise.
func (c *Controller) tryStartNetAttachInformer(ctx context.Context) bool {
	exists, err := c.isNetAttachCRDInstalled()
	if err != nil {
		klog.Warningf("failed to check if network attachment CRD exists: %v", err)
		return false
	}
	if !exists {
		return false
	}
	klog.Info("Network attachment CRD found, starting informer")
	c.startNetAttachInformer(ctx)
	return true
}

// StartNetAttachInformerFactory starts the network attachment definition (NAD) informer.
// This MUST be called before other informers that depend on NAD cache (Pod, Subnet, VpcNatGateway, etc.)
//
// The NAD CRD is optional - if installed, we start the informer synchronously and wait for
// cache sync before returning. This ensures NAD cache is ready when other controllers start
// processing resources that reference NADs.
//
// If the CRD is not installed at startup, we start a background goroutine to periodically
// check and start the informer when the CRD becomes available.
func (c *Controller) StartNetAttachInformerFactory(ctx context.Context) {
	if c.tryStartNetAttachInformer(ctx) {
		return
	}

	// CRD not found at startup, start background check loop
	klog.Info("Network attachment CRD not found at startup, will check periodically in background")
	ticker := time.NewTicker(10 * time.Second)
	go func() {
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if c.tryStartNetAttachInformer(ctx) {
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
}

func loadNetConf(bytes []byte) (*multustypes.DelegateNetConf, error) {
	delegateConf := &multustypes.DelegateNetConf{}
	if err := json.Unmarshal(bytes, &delegateConf.Conf); err != nil {
		return nil, logging.Errorf("LoadDelegateNetConf: error unmarshalling delegate config: %v", err)
	}

	if delegateConf.Conf.Type == "" {
		// The Multus list loader indexes Plugins[0] without checking for an empty list.
		if err := json.Unmarshal(bytes, &delegateConf.ConfList); err != nil {
			return nil, logging.Errorf("LoadDelegateNetConf: failed with: %v", err)
		}
		if len(delegateConf.ConfList.Plugins) == 0 {
			return nil, errors.New("NAD config requires a plugin type or a non-empty plugins list")
		}
		for _, plugin := range delegateConf.ConfList.Plugins {
			if plugin == nil || plugin.Type == "" {
				return nil, errors.New("missing NAD plugin type")
			}
		}
		delegateConf.ConfListPlugin = true
		delegateConf.Name = delegateConf.ConfList.Name
	}
	return delegateConf, nil
}

// attachmentIPAMDisabled reads the kube-ovn-specific field from the plugin selected by IsOvnNetwork.
func attachmentIPAMDisabled(data []byte, conf *multustypes.DelegateNetConf) (bool, error) {
	if conf.ConfListPlugin {
		var list struct {
			Plugins []json.RawMessage `json:"plugins"`
		}
		if err := json.Unmarshal(data, &list); err != nil {
			return false, err
		}
		for i, plugin := range conf.ConfList.Plugins {
			if plugin.Type == util.CniTypeName {
				data = list.Plugins[i]
				break
			}
		}
	}
	var options struct {
		DisableIPAM bool `json:"disableIPAM"`
	}
	if err := json.Unmarshal(data, &options); err != nil {
		return false, err
	}
	return options.DisableIPAM, nil
}
