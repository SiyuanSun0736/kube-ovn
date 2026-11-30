package controller

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	nadv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	"github.com/kubeovn/kube-ovn/pkg/netconf"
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

// ovnAttachmentConfig returns the kube-ovn plugin of a NAD (single plugin or conflist).
func ovnAttachmentConfig(data []byte) (*netconf.NetConf, error) {
	var config struct {
		Type    string            `json:"type"`
		Plugins []json.RawMessage `json:"plugins"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, err
	}
	plugins := config.Plugins
	if config.Type != "" {
		plugins = []json.RawMessage{data}
	}
	if len(plugins) == 0 {
		return nil, errors.New("NAD config requires a plugin type or a non-empty plugins list")
	}
	for _, raw := range plugins {
		var plugin struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(raw, &plugin); err != nil {
			return nil, err
		}
		if plugin.Type == "" {
			return nil, errors.New("missing NAD plugin type")
		}
		if plugin.Type == util.CniTypeName {
			var conf netconf.NetConf
			if err := json.Unmarshal(raw, &conf); err != nil {
				return nil, err
			}
			return &conf, nil
		}
	}
	return nil, nil
}
