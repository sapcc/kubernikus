package rest

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/sapcc/kubernikus/pkg/api/models"
	kubernikusv1 "github.com/sapcc/kubernikus/pkg/apis/kubernikus/v1"
)

// freezeTestKluster returns a kluster without nodes in the given phase.
func freezeTestKluster(phase models.KlusterPhase, freeze *models.FreezeStatus) *kubernikusv1.Kluster {
	return &kubernikusv1.Kluster{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-%s", "nase", ACCOUNT),
			Namespace: NAMESPACE,
			Labels:    map[string]string{"account": ACCOUNT},
		},
		Spec: models.KlusterSpec{
			Name:      "nase",
			Backup:    "on",
			NodePools: []models.NodePool{{Name: "pool", Size: 0, Flavor: "flavor", Image: "image", AvailabilityZone: "az"}},
		},
		Status: models.KlusterStatus{
			Phase:     phase,
			NodePools: []models.NodePoolInfo{{Name: "pool", Size: 0}},
			Freeze:    freeze,
		},
	}
}

var finalSnapshot = &models.FreezeStatus{Snapshot: "Full-00000000-00000042-1765000000", Revision: 42, Container: "container"}

func TestFreezeCluster(t *testing.T) {
	cases := []struct {
		Name   string
		Modify func(k *kubernikusv1.Kluster)
		Code   int
		Phase  models.KlusterPhase
	}{
		{"running", nil, 202, models.KlusterPhaseFreezing},
		{"running with an old freeze status", func(k *kubernikusv1.Kluster) { k.Status.Freeze = &models.FreezeStatus{Message: "old"} }, 202, models.KlusterPhaseFreezing},
		{"backup unset", func(k *kubernikusv1.Kluster) { k.Spec.Backup = "" }, 202, models.KlusterPhaseFreezing},
		{"freezing", func(k *kubernikusv1.Kluster) { k.Status.Phase = models.KlusterPhaseFreezing }, 202, models.KlusterPhaseFreezing},
		{"frozen", func(k *kubernikusv1.Kluster) { k.Status.Phase = models.KlusterPhaseFrozen }, 202, models.KlusterPhaseFrozen},
		{"creating", func(k *kubernikusv1.Kluster) { k.Status.Phase = models.KlusterPhaseCreating }, 409, models.KlusterPhaseCreating},
		{"upgrading", func(k *kubernikusv1.Kluster) { k.Status.Phase = models.KlusterPhaseUpgrading }, 409, models.KlusterPhaseUpgrading},
		{"unfreezing", func(k *kubernikusv1.Kluster) { k.Status.Phase = models.KlusterPhaseUnfreezing }, 409, models.KlusterPhaseUnfreezing},
		{"terminating", func(k *kubernikusv1.Kluster) { k.Status.Phase = models.KlusterPhaseTerminating }, 409, models.KlusterPhaseTerminating},
		{"pool size", func(k *kubernikusv1.Kluster) { k.Spec.NodePools[0].Size = 1 }, 409, models.KlusterPhaseRunning},
		{"running nodes", func(k *kubernikusv1.Kluster) { k.Status.NodePools[0].Running = 1 }, 409, models.KlusterPhaseRunning},
		{"pending migrations", func(k *kubernikusv1.Kluster) { k.Status.MigrationsPending = true }, 409, models.KlusterPhaseRunning},
		{"backup off", func(k *kubernikusv1.Kluster) { k.Spec.Backup = "off" }, 409, models.KlusterPhaseRunning},
		{"backup in S3", func(k *kubernikusv1.Kluster) { k.Spec.Backup = "externalAWS" }, 409, models.KlusterPhaseRunning},
		{"no cloud", func(k *kubernikusv1.Kluster) { k.Spec.NoCloud = true }, 409, models.KlusterPhaseRunning},
	}

	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			k := freezeTestKluster(models.KlusterPhaseRunning, nil)
			if c.Modify != nil {
				c.Modify(k)
			}
			handler, rt, cancel := createTestHandler(t, k)
			defer cancel()

			code, _, body := result(handler, createRequest("POST", "/api/v1/clusters/nase/freeze", ""))
			require.Equal(t, c.Code, code, "response: %s", string(body))

			stored, err := rt.Kubernikus.KubernikusV1().Klusters(NAMESPACE).Get(context.Background(), k.Name, metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, c.Phase, stored.Status.Phase)
			if c.Code == 202 {
				var response models.Kluster
				require.NoError(t, response.UnmarshalBinary(body))
				assert.Equal(t, c.Phase, response.Status.Phase)
			}
			if c.Phase == models.KlusterPhaseFreezing && k.Status.Phase == models.KlusterPhaseRunning {
				assert.Nil(t, stored.Status.Freeze, "a new freeze starts without a freeze status")
			}
		})
	}

	handler, _, cancel := createTestHandler(t)
	defer cancel()
	code, _, _ := result(handler, createRequest("POST", "/api/v1/clusters/nase/freeze", ""))
	assert.Equal(t, 404, code)
}

func TestUnfreezeCluster(t *testing.T) {
	cases := []struct {
		Name   string
		Phase  models.KlusterPhase
		Freeze *models.FreezeStatus
		Code   int
		After  models.KlusterPhase
	}{
		{"frozen", models.KlusterPhaseFrozen, finalSnapshot, 202, models.KlusterPhaseUnfreezing},
		{"freezing", models.KlusterPhaseFreezing, nil, 202, models.KlusterPhaseUnfreezing},
		{"unfreezing", models.KlusterPhaseUnfreezing, nil, 202, models.KlusterPhaseUnfreezing},
		{"handed over", models.KlusterPhaseFrozen, &models.FreezeStatus{Snapshot: "Full", HandedOver: true}, 409, models.KlusterPhaseFrozen},
		{"running", models.KlusterPhaseRunning, nil, 409, models.KlusterPhaseRunning},
	}

	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			k := freezeTestKluster(c.Phase, c.Freeze.DeepCopy())
			handler, rt, cancel := createTestHandler(t, k)
			defer cancel()

			code, _, body := result(handler, createRequest("POST", "/api/v1/clusters/nase/unfreeze", ""))
			require.Equal(t, c.Code, code, "response: %s", string(body))

			stored, err := rt.Kubernikus.KubernikusV1().Klusters(NAMESPACE).Get(context.Background(), k.Name, metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, c.After, stored.Status.Phase)
		})
	}
}

func TestHandoverCluster(t *testing.T) {
	cases := []struct {
		Name   string
		Phase  models.KlusterPhase
		Freeze *models.FreezeStatus
		Code   int
	}{
		{"frozen", models.KlusterPhaseFrozen, finalSnapshot, 200},
		{"already handed over", models.KlusterPhaseFrozen, &models.FreezeStatus{Snapshot: "Full", HandedOver: true}, 200},
		{"frozen without snapshot", models.KlusterPhaseFrozen, &models.FreezeStatus{}, 409},
		{"frozen without freeze status", models.KlusterPhaseFrozen, nil, 409},
		{"freezing", models.KlusterPhaseFreezing, nil, 409},
		{"running", models.KlusterPhaseRunning, nil, 409},
	}

	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			k := freezeTestKluster(c.Phase, c.Freeze.DeepCopy())
			handler, rt, cancel := createTestHandler(t, k)
			defer cancel()

			code, _, body := result(handler, createRequest("POST", "/api/v1/clusters/nase/handover", ""))
			require.Equal(t, c.Code, code, "response: %s", string(body))

			stored, err := rt.Kubernikus.KubernikusV1().Klusters(NAMESPACE).Get(context.Background(), k.Name, metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, c.Phase, stored.Status.Phase, "a handover doesn't change the phase")
			assert.Equal(t, c.Code == 200, stored.HandedOver())
			if c.Code == 200 {
				var response models.Kluster
				require.NoError(t, response.UnmarshalBinary(body))
				assert.True(t, response.Status.Freeze.HandedOver)
			}
		})
	}
}

func TestFreezeGuards(t *testing.T) {
	handedOver := &models.FreezeStatus{Snapshot: "Full", HandedOver: true}
	cases := []struct {
		Name       string
		Phase      models.KlusterPhase
		Freeze     *models.FreezeStatus
		UpdateCode int
		DeleteCode int
	}{
		{"running", models.KlusterPhaseRunning, nil, 200, 202},
		{"freezing", models.KlusterPhaseFreezing, nil, 400, 409},
		{"frozen", models.KlusterPhaseFrozen, finalSnapshot, 400, 409},
		{"frozen and handed over", models.KlusterPhaseFrozen, handedOver, 400, 202},
		{"unfreezing", models.KlusterPhaseUnfreezing, nil, 400, 409},
	}

	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			k := freezeTestKluster(c.Phase, c.Freeze.DeepCopy())
			handler, rt, cancel := createTestHandler(t, k)
			defer cancel()

			code, _, body := result(handler, createRequest("PUT", "/api/v1/clusters/nase", `{"name": "nase", "spec": {"nodePools": [{"name": "pool", "size": 3, "flavor": "flavor", "image": "image", "availabilityZone": "az"}]}}`))
			assert.Equal(t, c.UpdateCode, code, "PUT response: %s", string(body))
			stored, err := rt.Kubernikus.KubernikusV1().Klusters(NAMESPACE).Get(context.Background(), k.Name, metav1.GetOptions{})
			require.NoError(t, err)
			if c.UpdateCode != 200 {
				assert.Equal(t, int64(0), stored.Spec.NodePools[0].Size, "a refused update doesn't change the spec")
			}

			code, _, body = result(handler, createRequest("DELETE", "/api/v1/clusters/nase", ""))
			assert.Equal(t, c.DeleteCode, code, "DELETE response: %s", string(body))
			stored, err = rt.Kubernikus.KubernikusV1().Klusters(NAMESPACE).Get(context.Background(), k.Name, metav1.GetOptions{})
			if c.DeleteCode == 202 {
				assert.True(t, apierrors.IsNotFound(err), "the kluster is deleted")
			} else {
				require.NoError(t, err)
				assert.Equal(t, c.Phase, stored.Status.Phase, "a refused delete doesn't change the phase")
			}
		})
	}
}
