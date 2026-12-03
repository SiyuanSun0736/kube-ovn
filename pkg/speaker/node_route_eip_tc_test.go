package speaker

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/osrg/gobgp/v4/api"
	gobgp "github.com/osrg/gobgp/v4/pkg/server"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	listerv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	kubeovnlister "github.com/kubeovn/kube-ovn/pkg/client/listers/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

type failingTCManager struct {
	TCManager
	attachErr error
	syncErr   error
}

func (m *failingTCManager) Attach(string) error {
	return m.attachErr
}

func (m *failingTCManager) SyncEIPs(map[string]TCRedirectTarget, ...string) error {
	return m.syncErr
}

type trackingServicesLister struct {
	listerv1.ServiceLister
	listed bool
}

func (l *trackingServicesLister) List(labels.Selector) ([]*corev1.Service, error) {
	l.listed = true
	return nil, nil
}

func TestTCFailureDoesNotBlockServiceReconciliation(t *testing.T) {
	tcErr := errors.New("TC unavailable")
	for _, mgr := range []*failingTCManager{{attachErr: tcErr}, {syncErr: tcErr}} {
		nodes := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
		require.NoError(t, nodes.Add(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1", Labels: map[string]string{util.BgpSpeakLbVipLabel: "true"}}}))
		services := &trackingServicesLister{}
		c := &Controller{
			config:      &Configuration{NodeName: "node1", NodeRouteEIPMode: true, EnableTcBpfRedirect: true, EnableLbSvcAnnounce: true},
			eipLister:   kubeovnlister.NewIptablesEIPLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})),
			nodesLister: listerv1.NewNodeLister(nodes), servicesLister: services, tcManager: mgr,
		}
		require.ErrorIs(t, c.syncNodeRouteEIPs(), tcErr)
		require.True(t, services.listed, "TC errors must not prevent the independent Service VIP reconciliation")
	}
}

type trackingTCManager struct {
	TCManager
	cleanErr error
	cleaned  bool
}

func (m *trackingTCManager) Clean() error {
	m.cleaned = true
	return m.cleanErr
}

func TestTCCleanFailureRetriesUntilSuccess(t *testing.T) {
	mgr := &trackingTCManager{cleanErr: errors.New("permission denied")}
	services := &trackingServicesLister{}
	nodes := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	require.NoError(t, nodes.Add(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node1", Labels: map[string]string{util.BgpSpeakLbVipLabel: "true"}}}))
	c := &Controller{
		config:           &Configuration{NodeName: "node1", NodeRouteEIPMode: true, EnableTcBpfRedirect: false, EnableLbSvcAnnounce: true},
		tcManager:        mgr,
		tcCleanupPending: true,
		eipLister:        kubeovnlister.NewIptablesEIPLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})),
		servicesLister:   services,
		nodesLister:      listerv1.NewNodeLister(nodes),
	}
	// 第一次 Reconcile：Clean 失败，tcCleanupPending 必须保留为 true 以便下次重试，同时业务对账不被中断
	c.Reconcile()
	require.True(t, mgr.cleaned, "tcManager.Clean must be called")
	require.True(t, c.tcCleanupPending, "tcCleanupPending must be retained on Clean failure for retry")
	require.True(t, services.listed, "Reconciliation must proceed even if TC cleanup fails")

	// 第二次 Reconcile：故障恢复，Clean 成功，tcCleanupPending 清除为 false
	mgr.cleanErr = nil
	c.Reconcile()
	require.False(t, c.tcCleanupPending, "tcCleanupPending must be cleared when Clean succeeds")
}

// A Pod-only deletion leaves the EIP Ready. Both event-driven and scheduled
// reconciles must keep its TC entry without reinstalling the retiring target.
type recordingDrainTC struct {
	failingTCManager
	targets  map[string]TCRedirectTarget
	retained []string
}

func (m *recordingDrainTC) SyncEIPs(targets map[string]TCRedirectTarget, retained ...string) error {
	m.targets, m.retained = targets, retained
	return nil
}

func TestLocalNatGwPlannedDrain(t *testing.T) {
	const ip = "192.0.2.7"
	const gw = "test"
	end := metav1.NewTime(time.Now().Add(time.Minute))
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: util.GenNatGwPodName(gw), Namespace: "ns", Labels: util.GenNatGwLabels(gw), DeletionTimestamp: &end,
			Annotations: map[string]string{util.VpcNatGatewayExternalAttachmentModeAnnotation: util.NatGwExternalAttachmentModeRoutedVeth, util.NatGwDrainAnnotation: "true"},
		},
		Spec: corev1.PodSpec{NodeName: "node"}, Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	pods := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	require.NoError(t, pods.Add(pod))
	eips := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	eip := &kubeovnv1.IptablesEIP{
		ObjectMeta: metav1.ObjectMeta{Name: "eip", Annotations: map[string]string{util.BgpAnnotation: "true"}},
		Spec:       kubeovnv1.IptablesEIPSpec{V4ip: ip, NatGwDp: gw}, Status: kubeovnv1.IptablesEIPStatus{Ready: true},
	}
	require.NoError(t, eips.Add(eip))
	// Exercise real local RIB withdrawal without opening a listener or connecting peers.
	server := gobgp.NewBgpServer()
	go server.Serve()
	t.Cleanup(server.Stop)
	require.NoError(t, server.StartBgp(t.Context(), &api.StartBgpRequest{Global: &api.Global{Asn: 64512, RouterId: "127.0.0.1", ListenPort: -1}}))
	tc := &recordingDrainTC{}
	c := &Controller{
		config:       &Configuration{NodeName: "node", VpcNatGwNamespace: "ns", EnableTcBpfRedirect: true, RouterID: net.IPv4(127, 0, 0, 1), NeighborAddresses: []net.IP{net.IPv4(127, 0, 0, 2)}, BgpServer: server},
		gwPodsLister: listerv1.NewPodLister(pods), eipLister: kubeovnlister.NewIptablesEIPLister(eips), tcManager: tc,
	}
	require.NoError(t, c.addRoute(ip))
	require.True(t, c.isRouteAnnounced(ip))
	c.initTestQueue()
	defer c.eipQueue.ShutDown()
	remote := pod.DeepCopy()
	remote.Spec.NodeName = "other"
	c.enqueueNatGwPod(remote)
	require.Zero(t, c.eipQueue.Len())
	c.enqueueNatGwPod(cache.DeletedFinalStateUnknown{Obj: pod})
	require.Equal(t, 1, c.eipQueue.Len())
	key, _ := c.eipQueue.Get()
	c.eipQueue.Done(key)
	require.Equal(t, natGwPodSyncKey, key)
	for _, key := range []string{key, eip.Name} {
		require.NoError(t, c.handleAddOrUpdateNodeRouteEIP(key))
		require.False(t, c.isRouteAnnounced(ip))
		require.Empty(t, tc.targets)
		require.Equal(t, []string{ip}, tc.retained)
	}
	require.NoError(t, pods.Delete(pod))
	require.NoError(t, c.syncNodeRouteEIPs())
	require.Empty(t, tc.retained)
	rebuilt := pod.DeepCopy()
	rebuilt.DeletionTimestamp = nil
	require.False(t, natGwMemberInitialized(rebuilt))
	rebuilt.Annotations[util.VpcNatGatewayInitAnnotation] = "true"
	require.True(t, natGwMemberInitialized(rebuilt))
	// New UID without a host-veth target must not reacquire the VIP in the periodic path.
	rebuilt.UID = "replacement"
	require.NoError(t, pods.Add(rebuilt))
	c.subnetsLister = kubeovnlister.NewSubnetLister(cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{}))
	require.Error(t, c.syncNodeRouteEIPs())
	require.False(t, c.isRouteAnnounced(ip))
	past := metav1.NewTime(time.Now().Add(-time.Second))
	rebuilt.DeletionTimestamp = &past
	require.False(t, util.IsNatGwDraining(rebuilt))
}
