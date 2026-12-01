package controller

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

// Only the administrator's shared image is eligible for a partitioned rollout.
// Tenants cannot select arbitrary images for this privileged gateway container.
const routedRolloutKey = "ovn.kubernetes.io/routed-rollout"

func (c *Controller) setRoutedRollout(gw *kubeovnv1.VpcNatGateway, sts *appsv1.StatefulSet) error {
	raw, requested := gw.Annotations[routedRolloutKey]
	if !requested {
		return nil
	}
	var spec struct {
		Run       string `json:"run"`
		Image     string `json:"image"`
		Partition *int32 `json:"partition"`
	}
	if err := json.Unmarshal([]byte(raw), &spec); err != nil {
		return fmt.Errorf("gateway %s rollout: %w", gw.Name, err)
	}
	if gw.Annotations[util.NatGwRoutedNADAnnotation] == "" || len(validation.IsDNS1123Label(spec.Run)) != 0 || spec.Partition == nil || *spec.Partition < 0 || *spec.Partition >= *sts.Spec.Replicas {
		return fmt.Errorf("gateway %s has invalid rollout run or partition: %s", gw.Name, raw)
	}
	cm, err := c.configMapsLister.ConfigMaps(c.config.PodNamespace).Get(util.VpcNatConfig)
	if err != nil {
		return fmt.Errorf("gateway %s rollout image configuration: %w", gw.Name, err)
	}
	if strings.TrimSpace(spec.Image) == "" || (spec.Image != cm.Data["routedRolloutImage"] && spec.Image != cm.Data["image"]) {
		return fmt.Errorf("gateway %s rollout image %q is not enabled", gw.Name, spec.Image)
	}
	sts.Annotations = maps.Clone(sts.Annotations)
	if sts.Annotations == nil {
		sts.Annotations = map[string]string{}
	}
	sts.Annotations[routedRolloutKey] = raw
	sts.Spec.Template.Spec.Containers[0].Image = spec.Image
	sts.Spec.UpdateStrategy.RollingUpdate = &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr.To(*spec.Partition)}
	return nil
}

func routedRolloutChanged(old, next *appsv1.StatefulSet) bool {
	a, b := old.Annotations[routedRolloutKey], next.Annotations[routedRolloutKey]
	if a != b {
		return true
	}
	if b == "" {
		return false
	}
	return old.Spec.UpdateStrategy.Type != next.Spec.UpdateStrategy.Type || old.Spec.UpdateStrategy.RollingUpdate == nil || !ptr.Equal(old.Spec.UpdateStrategy.RollingUpdate.Partition, next.Spec.UpdateStrategy.RollingUpdate.Partition) || old.Spec.Template.Spec.Containers[0].Image != next.Spec.Template.Spec.Containers[0].Image
}
