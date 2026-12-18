package deorbit

import (
	"context"
	"testing"
	"time"

	"github.com/go-kit/log"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core_v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"

	"github.com/sapcc/kubernikus/pkg/api/models"
	v1 "github.com/sapcc/kubernikus/pkg/apis/kubernikus/v1"
	"github.com/sapcc/kubernikus/pkg/controller/config"
	kubernikusfake "github.com/sapcc/kubernikus/pkg/generated/clientset/fake"
	kubernikus_informers "github.com/sapcc/kubernikus/pkg/generated/informers/externalversions"
)

var (
	ServerTimeout = errors.NewServerTimeout(core_v1.Resource("services"), "GET", 0)
)

func TestDeorbit(testing *testing.T) {
	reconciler := &DeorbitReconciler{}

	deorbiter := &FakeDeorbiter{
		CinderPVCCount: 3,
		LBServiceCount: 2,
		SnapshotCount:  2,
	}

	err := reconciler.doDeorbit(deorbiter)
	err = reconciler.doSelfDestruct(deorbiter, err)
	assert.Equal(testing, true, deorbiter.HasCalledDeleteSnapshots)
	assert.Equal(testing, true, deorbiter.HasCalledDeletePersistentVolumeClaims)
	assert.Equal(testing, true, deorbiter.HasCalledDeleteServices)
	assert.Equal(testing, true, deorbiter.HasCalledWaitForSnapshotCleanup)
	assert.Equal(testing, true, deorbiter.HasCalledWaitForPersistentVolumeCleanup)
	assert.Equal(testing, true, deorbiter.HasCalledWaitForServiceCleanup)
	assert.Equal(testing, false, deorbiter.HasCalledSeldDestruct)
	assert.NoError(testing, err)

	deorbiter = &FakeDeorbiter{
		CinderPVCCount: 0,
		LBServiceCount: 0,
		SnapshotCount:  0,
	}

	err = reconciler.doDeorbit(deorbiter)
	err = reconciler.doSelfDestruct(deorbiter, err)
	assert.Equal(testing, true, deorbiter.HasCalledDeleteSnapshots)
	assert.Equal(testing, true, deorbiter.HasCalledDeletePersistentVolumeClaims)
	assert.Equal(testing, true, deorbiter.HasCalledDeleteServices)
	assert.Equal(testing, true, deorbiter.HasCalledWaitForSnapshotCleanup)
	assert.Equal(testing, true, deorbiter.HasCalledWaitForPersistentVolumeCleanup)
	assert.Equal(testing, true, deorbiter.HasCalledWaitForServiceCleanup)
	assert.Equal(testing, false, deorbiter.HasCalledSeldDestruct)
	assert.NoError(testing, err)

	deorbiter = &FakeDeorbiter{
		CinderPVCCount: 3,
		LBServiceCount: 2,
		SnapshotCount:  2,
		APIDown:        true,
	}

	err = reconciler.doDeorbit(deorbiter)
	assert.NoError(testing, err)
	err = reconciler.doSelfDestruct(deorbiter, ServerTimeout)
	assert.Equal(testing, true, deorbiter.HasCalledDeleteSnapshots)
	assert.Equal(testing, true, deorbiter.HasCalledDeletePersistentVolumeClaims)
	assert.Equal(testing, true, deorbiter.HasCalledDeleteServices)
	assert.Equal(testing, true, deorbiter.HasCalledWaitForSnapshotCleanup)
	assert.Equal(testing, true, deorbiter.HasCalledWaitForPersistentVolumeCleanup)
	assert.Equal(testing, true, deorbiter.HasCalledWaitForServiceCleanup)
	assert.Equal(testing, true, deorbiter.HasCalledSeldDestruct)
	assert.Equal(testing, APIUnavailable, deorbiter.SelfDestructReason)
	assert.NoError(testing, err)

	deorbiter = &FakeDeorbiter{
		CinderPVCCount: 3,
		LBServiceCount: 2,
		SnapshotCount:  2,
		Hanging:        true,
	}

	err = reconciler.doDeorbit(deorbiter)
	err = reconciler.doSelfDestruct(deorbiter, err)
	assert.Equal(testing, true, deorbiter.HasCalledDeleteSnapshots)
	assert.Equal(testing, true, deorbiter.HasCalledDeletePersistentVolumeClaims)
	assert.Equal(testing, true, deorbiter.HasCalledDeleteServices)
	assert.Equal(testing, true, deorbiter.HasCalledWaitForSnapshotCleanup)
	assert.Equal(testing, true, deorbiter.HasCalledWaitForPersistentVolumeCleanup)
	assert.Equal(testing, true, deorbiter.HasCalledWaitForServiceCleanup)
	assert.Equal(testing, true, deorbiter.HasCalledSeldDestruct)
	assert.Equal(testing, DeorbitHanging, deorbiter.SelfDestructReason)
	assert.NoError(testing, err)
}

func TestReconcileHandedOver(t *testing.T) {
	kluster := &v1.Kluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "nase-account",
			Namespace:         "kubernikus",
			DeletionTimestamp: &metav1.Time{Time: time.Now()},
			Finalizers:        []string{DeorbiterFinalizer, "groundctl"},
		},
		Status: models.KlusterStatus{
			Phase:  models.KlusterPhaseTerminating,
			Freeze: &models.FreezeStatus{Snapshot: "Full", HandedOver: true},
		},
	}
	client := kubernikusfake.NewSimpleClientset(kluster)
	informer := kubernikus_informers.NewSharedInformerFactory(client, 0).Kubernikus().V1().Klusters()
	require.NoError(t, informer.Informer().GetIndexer().Add(kluster))
	recorder := record.NewFakeRecorder(10)

	// Without OpenStack and kluster clients, a deorbit can't even start
	reconciler := &DeorbitReconciler{
		Clients:         config.Clients{Kubernikus: client},
		Recorder:        recorder,
		Logger:          log.NewNopLogger(),
		klusterInformer: informer,
	}

	requeue, err := reconciler.Reconcile(kluster)
	require.NoError(t, err)
	assert.False(t, requeue)

	stored, err := client.KubernikusV1().Klusters("kubernikus").Get(context.Background(), "nase-account", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, []string{"groundctl"}, stored.Finalizers, "the deorbiter finalizer is removed")
	select {
	case event := <-recorder.Events:
		assert.Contains(t, event, HandedOverReason)
	default:
		t.Error("no event recorded")
	}
}
