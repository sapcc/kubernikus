package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apps_v1 "k8s.io/api/apps/v1"
	api_v1 "k8s.io/api/core/v1"
	storage_v1 "k8s.io/api/storage/v1"
	meta_v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/workqueue"

	"github.com/sapcc/kubernikus/pkg/api/models"
	v1 "github.com/sapcc/kubernikus/pkg/apis/kubernikus/v1"
	kube "github.com/sapcc/kubernikus/pkg/client/kubernetes"
	"github.com/sapcc/kubernikus/pkg/controller/config"
	kubernikusfake "github.com/sapcc/kubernikus/pkg/generated/clientset/fake"
	kubernikus_informers "github.com/sapcc/kubernikus/pkg/generated/informers/externalversions"
)

const (
	freezeTestNamespace = "kubernikus"
	freezeTestKluster   = "nase-account"
)

// fakeSidecar answers like the etcd backup sidecar.
type fakeSidecar struct {
	mu         sync.Mutex
	fullStatus int
	fullBody   string
	deltas     int
	fullCalls  int
	revision   int64
	latest     string
}

func (s *fakeSidecar) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch r.URL.Path {
	case "/snapshot/full":
		s.fullCalls++
		if s.fullStatus != http.StatusOK {
			w.WriteHeader(s.fullStatus)
			fmt.Fprint(w, s.fullBody)
			return
		}
		s.revision += 10
		s.latest = fmt.Sprintf("Full-00000000-%08d-%d", s.revision, 1765000000+s.fullCalls)
		json.NewEncoder(w).Encode(etcdSnapshot{Kind: "Full", SnapName: s.latest, LastRevision: s.revision}) //nolint:errcheck
	case "/snapshot/latest":
		deltas := []etcdSnapshot{}
		for i := 0; i < s.deltas; i++ {
			deltas = append(deltas, etcdSnapshot{Kind: "Incr", SnapName: fmt.Sprintf("Incr-%d", i)})
		}
		json.NewEncoder(w).Encode(etcdLatestSnapshots{FullSnapshot: &etcdSnapshot{Kind: "Full", SnapName: s.latest}, DeltaSnapshots: deltas}) //nolint:errcheck
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (s *fakeSidecar) set(f func(s *fakeSidecar)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f(s)
}

type freezeTest struct {
	t          *testing.T
	op         *GroundControl
	kubernetes *fake.Clientset
	kubernikus *kubernikusfake.Clientset
	satellite  *fake.Clientset
	sidecar    *fakeSidecar
	recorder   *record.FakeRecorder
}

func controlPlaneTestDeployment(component string, replicas int32) *apps_v1.Deployment {
	name := freezeTestKluster + "-" + component
	return &apps_v1.Deployment{
		ObjectMeta: meta_v1.ObjectMeta{Name: name, Namespace: freezeTestNamespace, Labels: map[string]string{"release": freezeTestKluster}},
		Spec: apps_v1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &meta_v1.LabelSelector{MatchLabels: map[string]string{"app": name}},
		},
	}
}

// newFreezeTest starts groundctl's informers on fake clients: a kluster in the given phase
// with an etcd, an apiserver with 2 replicas and a few more control plane deployments
// (no dashboard), each with ready pods, and one node and one volume attachment in the kluster.
func newFreezeTest(t *testing.T, phase models.KlusterPhase) *freezeTest {
	kluster := &v1.Kluster{
		ObjectMeta: meta_v1.ObjectMeta{Name: freezeTestKluster, Namespace: freezeTestNamespace, UID: types.UID("uid")},
		Spec:       models.KlusterSpec{Name: "nase"},
		Status:     models.KlusterStatus{Phase: phase},
	}
	objects := []runtime.Object{}
	for _, d := range []*apps_v1.Deployment{
		controlPlaneTestDeployment("etcd", 1),
		controlPlaneTestDeployment("apiserver", 2),
		controlPlaneTestDeployment("dex", 1),
		controlPlaneTestDeployment("scheduler", 1),
		controlPlaneTestDeployment("cmanager", 1),
		controlPlaneTestDeployment("ccmanager", 1),
		controlPlaneTestDeployment("csi", 1),
	} {
		objects = append(objects, d)
		for i := int32(0); i < *d.Spec.Replicas; i++ {
			objects = append(objects, testPod(d, i))
		}
	}

	ft := &freezeTest{
		t:          t,
		kubernetes: fake.NewSimpleClientset(objects...),
		kubernikus: kubernikusfake.NewSimpleClientset(kluster),
		satellite: fake.NewSimpleClientset(
			&api_v1.Node{ObjectMeta: meta_v1.ObjectMeta{Name: "node"}},
			&storage_v1.VolumeAttachment{ObjectMeta: meta_v1.ObjectMeta{Name: "attachment"}},
		),
		sidecar:  &fakeSidecar{fullStatus: http.StatusOK},
		recorder: record.NewFakeRecorder(100),
	}
	server := httptest.NewServer(ft.sidecar)
	t.Cleanup(server.Close)

	kubernikusInformers := kubernikus_informers.NewSharedInformerFactory(ft.kubernikus, 0)
	kubernetesInformers := informers.NewSharedInformerFactory(ft.kubernetes, 0)
	ft.op = &GroundControl{
		Clients: config.Clients{
			Kubernetes: ft.kubernetes,
			Kubernikus: ft.kubernikus,
			Satellites: &kube.MockSharedClientFactory{Clientset: ft.satellite},
		},
		Recorder:        ft.recorder,
		queue:           workqueue.NewNamedRateLimitingQueue(workqueue.DefaultControllerRateLimiter(), "test"), // nolint: staticcheck
		klusterInformer: kubernikusInformers.Kubernikus().V1().Klusters(),
		podInformer:     kubernetesInformers.Core().V1().Pods(),
		Logger:          log.NewNopLogger(),
		etcdBackupURL:   func(*v1.Kluster) string { return server.URL },
	}
	ft.op.klusterInformer.Informer()
	ft.op.podInformer.Informer()
	stop := make(chan struct{})
	t.Cleanup(func() {
		close(stop)
		ft.op.queue.ShutDown()
	})
	kubernikusInformers.Start(stop)
	kubernetesInformers.Start(stop)
	kubernikusInformers.WaitForCacheSync(stop)
	kubernetesInformers.WaitForCacheSync(stop)
	return ft
}

func testPod(d *apps_v1.Deployment, i int32) *api_v1.Pod {
	podLabels := map[string]string{"release": freezeTestKluster}
	for k, v := range d.Spec.Selector.MatchLabels {
		podLabels[k] = v
	}
	return &api_v1.Pod{
		ObjectMeta: meta_v1.ObjectMeta{Name: fmt.Sprintf("%s-%d", d.Name, i), Namespace: d.Namespace, Labels: podLabels},
		Status:     api_v1.PodStatus{Conditions: []api_v1.PodCondition{{Type: api_v1.PodReady, Status: api_v1.ConditionTrue}}},
	}
}

// reconcile runs groundctl's handler once the informer caches have caught up with the fake clients.
func (ft *freezeTest) reconcile() error {
	ft.waitForCaches()
	return ft.op.handler(freezeTestNamespace + "/" + freezeTestKluster)
}

func (ft *freezeTest) waitForCaches() {
	require.Eventually(ft.t, func() bool {
		cached, err := ft.op.klusterInformer.Lister().Klusters(freezeTestNamespace).Get(freezeTestKluster)
		if err != nil {
			return false
		}
		stored := ft.kluster()
		pods, err := ft.op.podInformer.Lister().List(labels.Everything())
		if err != nil {
			return false
		}
		list, err := ft.kubernetes.CoreV1().Pods(freezeTestNamespace).List(context.Background(), meta_v1.ListOptions{})
		return err == nil && reflect.DeepEqual(cached.Status, stored.Status) && len(pods) == len(list.Items)
	}, 5*time.Second, 10*time.Millisecond)
}

func (ft *freezeTest) kluster() *v1.Kluster {
	kluster, err := ft.kubernikus.KubernikusV1().Klusters(freezeTestNamespace).Get(context.Background(), freezeTestKluster, meta_v1.GetOptions{})
	require.NoError(ft.t, err)
	return kluster
}

func (ft *freezeTest) setPhase(phase models.KlusterPhase) {
	kluster := ft.kluster()
	kluster.Status.Phase = phase
	_, err := ft.kubernikus.KubernikusV1().Klusters(freezeTestNamespace).Update(context.Background(), kluster, meta_v1.UpdateOptions{})
	require.NoError(ft.t, err)
}

func (ft *freezeTest) deployment(component string) *apps_v1.Deployment {
	d, err := ft.kubernetes.AppsV1().Deployments(freezeTestNamespace).Get(context.Background(), freezeTestKluster+"-"+component, meta_v1.GetOptions{})
	require.NoError(ft.t, err)
	return d
}

// runDeployments does the deployment controller's job: it deletes or creates ready pods
// until each deployment has as many as its replicas.
func (ft *freezeTest) runDeployments() {
	deployments, err := ft.kubernetes.AppsV1().Deployments(freezeTestNamespace).List(context.Background(), meta_v1.ListOptions{})
	require.NoError(ft.t, err)
	for i := range deployments.Items {
		d := &deployments.Items[i]
		pods, err := ft.kubernetes.CoreV1().Pods(freezeTestNamespace).List(context.Background(), meta_v1.ListOptions{LabelSelector: labels.SelectorFromSet(d.Spec.Selector.MatchLabels).String()})
		require.NoError(ft.t, err)
		for j := int(*d.Spec.Replicas); j < len(pods.Items); j++ {
			require.NoError(ft.t, ft.kubernetes.CoreV1().Pods(freezeTestNamespace).Delete(context.Background(), pods.Items[j].Name, meta_v1.DeleteOptions{}))
		}
		for j := int32(len(pods.Items)); j < *d.Spec.Replicas; j++ {
			_, err := ft.kubernetes.CoreV1().Pods(freezeTestNamespace).Create(context.Background(), testPod(d, j), meta_v1.CreateOptions{})
			require.NoError(ft.t, err)
		}
	}
}

func (ft *freezeTest) detachNodes() {
	require.NoError(ft.t, ft.satellite.CoreV1().Nodes().Delete(context.Background(), "node", meta_v1.DeleteOptions{}))
	require.NoError(ft.t, ft.satellite.StorageV1().VolumeAttachments().Delete(context.Background(), "attachment", meta_v1.DeleteOptions{}))
}

func (ft *freezeTest) assertReplicas(component string, replicas int32, annotation string) {
	d := ft.deployment(component)
	assert.Equal(ft.t, replicas, *d.Spec.Replicas, "replicas of %s", component)
	value, frozen := d.Annotations[FrozenReplicasAnnotation]
	if annotation == "" {
		assert.False(ft.t, frozen, "%s has no %s annotation", component, FrozenReplicasAnnotation)
	} else {
		assert.Equal(ft.t, annotation, value, "%s annotation of %s", FrozenReplicasAnnotation, component)
	}
}

func (ft *freezeTest) events() []string {
	var events []string
	for {
		select {
		case event := <-ft.recorder.Events:
			events = append(events, event)
		default:
			return events
		}
	}
}

func TestFreezeAndUnfreeze(t *testing.T) {
	ft := newFreezeTest(t, models.KlusterPhaseFreezing)
	components := []string{"apiserver", "dex", "scheduler", "cmanager", "ccmanager", "csi"}

	// 1. The node and its volume are still there: nothing is stopped yet
	require.NoError(t, ft.reconcile())
	assert.Equal(t, "waiting for 1 nodes and 1 volume attachments to be gone", ft.kluster().Status.Freeze.Message)
	ft.assertReplicas("apiserver", 2, "")
	ft.detachNodes()

	// 2. The control plane except etcd is scaled to 0
	require.NoError(t, ft.reconcile())
	assert.Equal(t, "waiting for 7 control plane pods to stop", ft.kluster().Status.Freeze.Message)
	ft.assertReplicas("apiserver", 0, "2")
	for _, component := range components[1:] {
		ft.assertReplicas(component, 0, "1")
	}
	ft.assertReplicas("etcd", 1, "")
	assert.Equal(t, 0, ft.sidecar.fullCalls, "no snapshot while the apiserver pods still run")
	ft.runDeployments()

	// 3. Final snapshot, then etcd is scaled to 0
	require.NoError(t, ft.reconcile())
	freeze := ft.kluster().Status.Freeze
	require.NotNil(t, freeze)
	assert.Equal(t, "Full-00000000-00000010-1765000001", freeze.Snapshot)
	assert.Equal(t, int64(10), freeze.Revision)
	assert.Equal(t, "kubernikus-etcd-backup-nase-uid", freeze.Container)
	_, err := time.Parse(time.RFC3339, freeze.TakenAt)
	assert.NoError(t, err, "takenAt is RFC 3339")
	assert.Empty(t, freeze.Message)
	assert.Equal(t, models.KlusterPhaseFreezing, ft.kluster().Status.Phase, "Frozen only when etcd is gone")
	ft.assertReplicas("etcd", 0, "1")
	ft.runDeployments()

	// 4. Frozen, without a second snapshot
	require.NoError(t, ft.reconcile())
	assert.Equal(t, models.KlusterPhaseFrozen, ft.kluster().Status.Phase)
	assert.Equal(t, 1, ft.sidecar.fullCalls)
	events := ft.events()
	assert.Contains(t, events, "Normal FinalSnapshot Final etcd snapshot Full-00000000-00000010-1765000001 taken at revision 10")
	assert.Contains(t, events, "Normal Frozen Frozen kluster")

	// groundctl leaves a frozen kluster alone
	require.NoError(t, ft.reconcile())
	assert.Equal(t, models.KlusterPhaseFrozen, ft.kluster().Status.Phase)
	ft.assertReplicas("etcd", 0, "1")

	// 5. Unfreeze: etcd first
	ft.setPhase(models.KlusterPhaseUnfreezing)
	require.NoError(t, ft.reconcile())
	ft.assertReplicas("etcd", 1, "")
	ft.assertReplicas("apiserver", 0, "2")
	ft.runDeployments()

	// 6. then the rest with the replicas from before the freeze
	require.NoError(t, ft.reconcile())
	ft.assertReplicas("apiserver", 2, "")
	for _, component := range components[1:] {
		ft.assertReplicas(component, 1, "")
	}
	assert.Equal(t, models.KlusterPhaseUnfreezing, ft.kluster().Status.Phase, "Running only when all pods are ready")
	ft.runDeployments()

	// 7. Running, without the freeze status
	require.NoError(t, ft.reconcile())
	assert.Equal(t, models.KlusterPhaseRunning, ft.kluster().Status.Phase)
	assert.Nil(t, ft.kluster().Status.Freeze)
	assert.Contains(t, ft.events(), "Normal Running Running kluster")
}

func TestFreezeSnapshotFailures(t *testing.T) {
	ft := newFreezeTest(t, models.KlusterPhaseFreezing)
	ft.detachNodes()
	require.NoError(t, ft.reconcile())
	ft.runDeployments()

	// The sidecar is in its upload backoff
	ft.sidecar.set(func(s *fakeSidecar) {
		s.fullStatus = http.StatusInternalServerError
		s.fullBody = "snapshotter is not active"
	})
	assert.Error(t, ft.reconcile())
	assert.Equal(t, "final snapshot failed: 500 Internal Server Error: snapshotter is not active", ft.kluster().Status.Freeze.Message)
	assert.Empty(t, ft.kluster().Status.Freeze.Snapshot)
	ft.assertReplicas("etcd", 1, "")

	// Something wrote to etcd after the snapshot
	ft.sidecar.set(func(s *fakeSidecar) {
		s.fullStatus = http.StatusOK
		s.deltas = 1
	})
	assert.Error(t, ft.reconcile())
	assert.Equal(t, "etcd changed after the final snapshot Full-00000000-00000010-1765000002", ft.kluster().Status.Freeze.Message)
	assert.Empty(t, ft.kluster().Status.Freeze.Snapshot)
	ft.assertReplicas("etcd", 1, "")

	// The next try takes a new snapshot
	ft.sidecar.set(func(s *fakeSidecar) { s.deltas = 0 })
	require.NoError(t, ft.reconcile())
	assert.Equal(t, "Full-00000000-00000020-1765000003", ft.kluster().Status.Freeze.Snapshot)
	assert.Empty(t, ft.kluster().Status.Freeze.Message)
	ft.assertReplicas("etcd", 0, "1")
}

func TestUnfreezeDuringFreeze(t *testing.T) {
	ft := newFreezeTest(t, models.KlusterPhaseFreezing)
	ft.detachNodes()
	require.NoError(t, ft.reconcile())
	ft.runDeployments()
	require.NoError(t, ft.reconcile())
	ft.runDeployments()
	ft.waitForCaches()

	// The API sets Unfreezing while groundctl still works with a kluster in Freezing
	stale := ft.kluster()
	require.Equal(t, models.KlusterPhaseFreezing, stale.Status.Phase)
	ft.setPhase(models.KlusterPhaseUnfreezing)
	ft.waitForCaches()
	require.NoError(t, ft.op.freezeKluster(stale))
	assert.Equal(t, models.KlusterPhaseUnfreezing, ft.kluster().Status.Phase, "the freeze doesn't undo the unfreeze")

	// The unfreeze starts everything again
	require.NoError(t, ft.reconcile())
	ft.runDeployments()
	require.NoError(t, ft.reconcile())
	ft.runDeployments()
	require.NoError(t, ft.reconcile())
	assert.Equal(t, models.KlusterPhaseRunning, ft.kluster().Status.Phase)
	assert.Nil(t, ft.kluster().Status.Freeze)
	ft.assertReplicas("etcd", 1, "")
	ft.assertReplicas("apiserver", 2, "")
}

func TestFreezeWaitsForTheCache(t *testing.T) {
	ft := newFreezeTest(t, models.KlusterPhaseFreezing)
	ft.detachNodes()
	require.NoError(t, ft.reconcile())
	ft.runDeployments()
	require.NoError(t, ft.reconcile())
	ft.waitForCaches()

	// A kluster from a cache that doesn't show the recorded snapshot yet, with etcd stopped
	stale := ft.kluster()
	stale.Status.Freeze = nil
	require.NoError(t, ft.op.freezeKluster(stale))
	ft.assertReplicas("etcd", 0, "1")
	assert.Equal(t, 1, ft.sidecar.fullCalls, "no second snapshot")
}

func TestFreezeKeepsComponentsAtZero(t *testing.T) {
	ft := newFreezeTest(t, models.KlusterPhaseFreezing)
	_, err := ft.kubernetes.AppsV1().Deployments(freezeTestNamespace).Create(context.Background(), controlPlaneTestDeployment("dashboard", 0), meta_v1.CreateOptions{})
	require.NoError(t, err)
	ft.detachNodes()
	for i := 0; i < 3; i++ {
		require.NoError(t, ft.reconcile())
		ft.runDeployments()
	}
	require.Equal(t, models.KlusterPhaseFrozen, ft.kluster().Status.Phase)
	ft.assertReplicas("dashboard", 0, "0")

	ft.setPhase(models.KlusterPhaseUnfreezing)
	for i := 0; i < 3; i++ {
		require.NoError(t, ft.reconcile())
		ft.runDeployments()
	}
	assert.Equal(t, models.KlusterPhaseRunning, ft.kluster().Status.Phase, "a component at 0 doesn't block the unfreeze")
	ft.assertReplicas("dashboard", 0, "")
	ft.assertReplicas("apiserver", 2, "")
}

func TestFreezeDoesntStartEtcd(t *testing.T) {
	ft := newFreezeTest(t, models.KlusterPhaseFreezing)
	etcd := ft.deployment("etcd")
	zero := int32(0)
	etcd.Spec.Replicas = &zero
	_, err := ft.kubernetes.AppsV1().Deployments(freezeTestNamespace).Update(context.Background(), etcd, meta_v1.UpdateOptions{})
	require.NoError(t, err)
	ft.detachNodes()
	require.NoError(t, ft.reconcile())
	ft.runDeployments()

	// Someone stopped etcd: the freeze waits for an operator instead of starting it
	require.NoError(t, ft.reconcile())
	assert.Equal(t, "waiting for etcd to be ready", ft.kluster().Status.Freeze.Message)
	assert.Equal(t, 0, ft.sidecar.fullCalls)
	ft.assertReplicas("etcd", 0, "")
}
