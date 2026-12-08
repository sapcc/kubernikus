package handlers

import (
	"github.com/go-openapi/runtime/middleware"

	"github.com/sapcc/kubernikus/pkg/api"
	"github.com/sapcc/kubernikus/pkg/api/models"
	"github.com/sapcc/kubernikus/pkg/api/rest/operations"
	v1 "github.com/sapcc/kubernikus/pkg/apis/kubernikus/v1"
)

func NewFreezeCluster(rt *api.Runtime) operations.FreezeClusterHandler {
	return &freezeCluster{rt}
}

type freezeCluster struct {
	*api.Runtime
}

// Handle sets the phase Freezing. Groundctl then takes the final snapshot, scales the
// control plane and etcd to 0 and sets the phase Frozen.
func (d *freezeCluster) Handle(params operations.FreezeClusterParams, principal *models.Principal) middleware.Responder {
	kluster, err := editCluster(d.Kubernikus.KubernikusV1().Klusters(d.Namespace), principal, params.Name, func(kluster *v1.Kluster) error {
		switch kluster.Status.Phase {
		case models.KlusterPhaseFreezing, models.KlusterPhaseFrozen:
			return nil // nothing to change
		case models.KlusterPhaseRunning:
		default:
			return newConflict("Cluster can be frozen in state %s only", models.KlusterPhaseRunning)
		}
		if err := checkFreezable(kluster); err != nil {
			return err
		}
		kluster.Status.Phase = models.KlusterPhaseFreezing
		kluster.Status.Freeze = nil
		return nil
	})
	if err != nil {
		d.Logger.Log("msg", "Failed to freeze cluster", "kluster", qualifiedName(params.Name, principal.Account), "err", err)
		return errorResponseFor(&operations.FreezeClusterDefault{}, err)
	}

	return operations.NewFreezeClusterAccepted().WithPayload(klusterFromCRD(kluster))
}

// checkFreezable checks that a running kluster can be frozen: no pending migrations,
// backups in Swift, and no nodes left.
func checkFreezable(kluster *v1.Kluster) error {
	if kluster.Disabled() {
		return newConflict("Cluster has pending migrations")
	}
	if kluster.Spec.NoCloud || (kluster.Spec.Backup != "" && kluster.Spec.Backup != "on") {
		return newConflict("Cluster has no etcd backups in Swift")
	}
	for _, pool := range kluster.Spec.NodePools {
		if pool.Size != 0 {
			return newConflict("Node pool %s has size %d: scale all node pools to 0 first", pool.Name, pool.Size)
		}
	}
	for _, pool := range kluster.Status.NodePools {
		if pool.Running != 0 {
			return newConflict("Node pool %s still has %d running nodes", pool.Name, pool.Running)
		}
	}
	return nil
}
