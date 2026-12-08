package hammertime

import (
	"testing"
	"time"

	kitlog "github.com/go-kit/log"
	"github.com/stretchr/testify/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/record"

	"github.com/sapcc/kubernikus/pkg/api/models"
	v1 "github.com/sapcc/kubernikus/pkg/apis/kubernikus/v1"
	kube "github.com/sapcc/kubernikus/pkg/client/kubernetes"
)

func newTestController() (*hammertimeController, *fake.Clientset, *fake.Clientset) {
	client := fake.NewSimpleClientset()
	satellite := fake.NewSimpleClientset()
	return &hammertimeController{
		client:     client,
		satellites: &kube.MockSharedClientFactory{Clientset: satellite},
		timeout:    time.Minute,
		logger:     kitlog.NewNopLogger(),
		recorder:   record.NewFakeRecorder(10),
	}, client, satellite
}

func TestReconcileLeavesFrozenKlustersAlone(t *testing.T) {
	cases := []struct {
		Name   string
		Phase  models.KlusterPhase
		Freeze *models.FreezeStatus
	}{
		{"freezing", models.KlusterPhaseFreezing, nil},
		{"frozen", models.KlusterPhaseFrozen, &models.FreezeStatus{Snapshot: "Full"}},
		{"unfreezing", models.KlusterPhaseUnfreezing, nil},
		{"terminating after a handover", models.KlusterPhaseTerminating, &models.FreezeStatus{Snapshot: "Full", HandedOver: true}},
	}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			controller, client, satellite := newTestController()
			kluster := &v1.Kluster{
				ObjectMeta: metav1.ObjectMeta{Name: "nase-account", Namespace: "kubernikus"},
				Status:     models.KlusterStatus{Phase: c.Phase, Freeze: c.Freeze},
			}
			assert.NoError(t, controller.Reconcile(kluster))
			assert.Empty(t, client.Actions(), "the control plane is left alone")
			assert.Empty(t, satellite.Actions(), "the kluster is left alone")
		})
	}

	// For comparison: in other phases than Running, hammertime looks for the cloud controller manager to scale it up
	controller, client, _ := newTestController()
	kluster := &v1.Kluster{
		ObjectMeta: metav1.ObjectMeta{Name: "nase-account", Namespace: "kubernikus"},
		Status:     models.KlusterStatus{Phase: models.KlusterPhaseUpgrading},
	}
	controller.Reconcile(kluster) //nolint:errcheck // no deployment to find
	assert.NotEmpty(t, client.Actions())
}
