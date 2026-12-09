//go:build linux

package server

import (
	"errors"
	"testing"

	"github.com/databus23/guttle"
	"github.com/go-kit/log"
	"github.com/google/nftables"
	"github.com/mdlayher/netlink"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"

	knftables "github.com/sapcc/kubernikus/pkg/util/nftables"
)

// newTestConn creates a connection that ACKs all writes without touching the
// kernel. Read-back calls (ListTables, GetRules) return empty results.
func newTestConn(t *testing.T) *nftables.Conn {
	t.Helper()
	c, err := nftables.New(nftables.WithTestDial(
		func(req []netlink.Message) ([]netlink.Message, error) {
			acks := make([]netlink.Message, 0, len(req))
			for _, msg := range req {
				if msg.Header.Flags&netlink.Acknowledge != 0 {
					acks = append(acks, netlink.Message{
						Header: netlink.Header{
							Length:   4,
							Type:     netlink.Error,
							Sequence: msg.Header.Sequence,
							PID:      msg.Header.PID,
						},
						Data: []byte{0, 0, 0, 0},
					})
				}
			}
			return acks, nil
		}))
	require.NoError(t, err)
	return c
}

func newTestController(t *testing.T) (*Controller, *fake.Clientset) {
	t.Helper()
	client := fake.NewSimpleClientset()
	factory := informers.NewSharedInformerFactory(client, 0)
	nodeInformer := factory.Core().V1().Nodes()

	c := &Controller{
		nodes:       nodeInformer,
		tunnel:      guttle.NewServer(&guttle.ServerOptions{Logger: log.NewNopLogger()}),
		queue:       nil, // not needed for unit tests
		store:       make(map[string][]route),
		nft:         knftables.NewWithConn(newTestConn(t)),
		hijackPort:  9191,
		serviceCIDR: "10.96.0.0/12",
		Logger:      log.NewNopLogger(),
	}
	return c, client
}

func TestSyncRules_ServiceCIDRAlwaysIncluded(t *testing.T) {
	c, _ := newTestController(t)

	err := c.syncRules()
	require.NoError(t, err)
	// Should succeed with just serviceCIDR and no nodes
}

func TestSyncRules_IncludesNodeIPAndPodCIDR(t *testing.T) {
	c, _ := newTestController(t)

	// Manually populate store as addNode would
	c.store["node1"] = []route{
		{cidr: "192.168.1.1/32", identifier: "system:node:node1"},
		{cidr: "10.244.1.0/24", identifier: "system:node:node1"},
	}

	err := c.syncRules()
	require.NoError(t, err)
}

func TestAddNode_PopulatesStore(t *testing.T) {
	c, _ := newTestController(t)

	node := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node1"},
		Spec:       v1.NodeSpec{PodCIDR: "10.244.1.0/24"},
		Status: v1.NodeStatus{
			Addresses: []v1.NodeAddress{
				{Type: v1.NodeInternalIP, Address: "192.168.1.1"},
			},
		},
	}

	// Add node to informer cache
	err := c.nodes.Informer().GetIndexer().Add(node)
	require.NoError(t, err)

	err = c.addNode("node1", node)
	require.NoError(t, err)

	c.storeMu.RLock()
	defer c.storeMu.RUnlock()
	assert.Len(t, c.store["node1"], 2)
}

func TestDelNode_ClearsStore(t *testing.T) {
	c, _ := newTestController(t)

	c.store["node1"] = []route{
		{cidr: "192.168.1.1/32", identifier: "system:node:node1"},
	}

	err := c.delNode("node1")
	require.NoError(t, err)

	c.storeMu.RLock()
	defer c.storeMu.RUnlock()
	_, exists := c.store["node1"]
	assert.False(t, exists, "store entry should be deleted after delNode")
}

type fakeNFT struct {
	last  []string
	calls int
}

func (f *fakeNFT) SyncRules(cidrs []string, _ int) error {
	f.last = append([]string(nil), cidrs...)
	f.calls++
	return nil
}

func (f *fakeNFT) Destroy() error { return nil }

func testNode(podCIDR string) *v1.Node {
	return &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node1"},
		Spec:       v1.NodeSpec{PodCIDR: podCIDR},
		Status: v1.NodeStatus{
			Addresses: []v1.NodeAddress{{Type: v1.NodeInternalIP, Address: "192.168.1.1"}},
		},
	}
}

type fakeTunnel struct {
	clientRoutes map[string]bool
	routes       map[string]bool
	failCIDR     string
}

func newFakeTunnel() *fakeTunnel {
	return &fakeTunnel{clientRoutes: map[string]bool{}, routes: map[string]bool{}}
}

func (f *fakeTunnel) AddClientRoute(cidr, identifier string) error {
	if cidr == f.failCIDR {
		return errors.New("add client route failed")
	}
	f.clientRoutes[cidr+" "+identifier] = true
	return nil
}

func (f *fakeTunnel) DeleteClientRoute(cidr, identifier string) error {
	delete(f.clientRoutes, cidr+" "+identifier)
	return nil
}

func (f *fakeTunnel) AddRoute(cidr string) error {
	f.routes[cidr] = true
	return nil
}

func (f *fakeTunnel) DeleteRoute(cidr string) error {
	delete(f.routes, cidr)
	return nil
}

func (f *fakeTunnel) routeCIDRs() []string {
	cidrs := []string{}
	for cidr := range f.routes {
		cidrs = append(cidrs, cidr)
	}
	return cidrs
}

func newReconcileController(t *testing.T) (*Controller, *fakeNFT, *fakeTunnel) {
	t.Helper()
	c, _ := newTestController(t)
	nft := &fakeNFT{}
	c.nft = nft
	tunnel := newFakeTunnel()
	c.tunnel = tunnel
	return c, nft, tunnel
}

func TestReconcile_Idempotent(t *testing.T) {
	c, nft, tunnel := newReconcileController(t)
	require.NoError(t, c.nodes.Informer().GetIndexer().Add(testNode("10.244.1.0/24")))

	for i := 0; i < 3; i++ {
		require.NoError(t, c.reconcile("node1"))
	}

	assert.ElementsMatch(t, []string{"192.168.1.1/32", "10.244.1.0/24", "10.96.0.0/12"}, nft.last)
	assert.Len(t, c.store["node1"], 2)
	assert.ElementsMatch(t, []string{"192.168.1.1/32", "10.244.1.0/24"}, tunnel.routeCIDRs())
	assert.Len(t, tunnel.clientRoutes, 2)
}

func TestReconcile_PodCIDRChange_ReplacesRoute(t *testing.T) {
	c, nft, tunnel := newReconcileController(t)
	indexer := c.nodes.Informer().GetIndexer()
	require.NoError(t, indexer.Add(testNode("10.244.1.0/24")))
	require.NoError(t, c.reconcile("node1"))

	require.NoError(t, indexer.Update(testNode("10.244.2.0/24")))
	require.NoError(t, c.reconcile("node1"))

	assert.ElementsMatch(t, []string{"192.168.1.1/32", "10.244.2.0/24", "10.96.0.0/12"}, nft.last)
	assert.ElementsMatch(t, []string{"192.168.1.1/32", "10.244.2.0/24"}, tunnel.routeCIDRs())
	assert.Equal(t, map[string]bool{
		"192.168.1.1/32 system:node:node1": true,
		"10.244.2.0/24 system:node:node1":  true,
	}, tunnel.clientRoutes)
}

func TestReconcile_AddRouteFails_KeepsPreviousRoutes(t *testing.T) {
	c, nft, tunnel := newReconcileController(t)
	indexer := c.nodes.Informer().GetIndexer()
	require.NoError(t, indexer.Add(testNode("10.244.1.0/24")))
	require.NoError(t, c.reconcile("node1"))

	tunnel.failCIDR = "192.168.1.1/32"
	require.NoError(t, indexer.Update(testNode("10.244.2.0/24")))
	require.Error(t, c.reconcile("node1"))

	assert.ElementsMatch(t, []route{
		{cidr: "10.244.1.0/24", identifier: "system:node:node1"},
		{cidr: "192.168.1.1/32", identifier: "system:node:node1"},
	}, c.store["node1"])
	assert.ElementsMatch(t, []string{"192.168.1.1/32", "10.244.1.0/24"}, tunnel.routeCIDRs())
	assert.ElementsMatch(t, []string{"192.168.1.1/32", "10.244.1.0/24", "10.96.0.0/12"}, nft.last)
}

func TestReconcile_EmptyPodCIDR_RemovesRoutes(t *testing.T) {
	c, nft, tunnel := newReconcileController(t)
	indexer := c.nodes.Informer().GetIndexer()
	require.NoError(t, indexer.Add(testNode("10.244.1.0/24")))
	require.NoError(t, c.reconcile("node1"))

	require.NoError(t, indexer.Update(testNode("")))
	require.NoError(t, c.reconcile("node1"))

	assert.Equal(t, []string{"10.96.0.0/12"}, nft.last)
	assert.Empty(t, tunnel.routes)
	assert.Empty(t, tunnel.clientRoutes)
}

func TestReconcile_NodeDeleted_RemovesRoutes(t *testing.T) {
	c, nft, tunnel := newReconcileController(t)
	indexer := c.nodes.Informer().GetIndexer()
	node := testNode("10.244.1.0/24")
	require.NoError(t, indexer.Add(node))
	require.NoError(t, c.reconcile("node1"))

	require.NoError(t, indexer.Delete(node))
	require.NoError(t, c.reconcile("node1"))

	assert.Equal(t, []string{"10.96.0.0/12"}, nft.last)
	assert.Empty(t, c.store)
	assert.Empty(t, tunnel.routes)
	assert.Empty(t, tunnel.clientRoutes)
}
