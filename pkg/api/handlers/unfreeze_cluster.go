package handlers

import (
	"github.com/go-openapi/runtime/middleware"

	"github.com/sapcc/kubernikus/pkg/api"
	"github.com/sapcc/kubernikus/pkg/api/models"
	"github.com/sapcc/kubernikus/pkg/api/rest/operations"
	v1 "github.com/sapcc/kubernikus/pkg/apis/kubernikus/v1"
)

func NewUnfreezeCluster(rt *api.Runtime) operations.UnfreezeClusterHandler {
	return &unfreezeCluster{rt}
}

type unfreezeCluster struct {
	*api.Runtime
}

// Handle sets the phase Unfreezing. Groundctl then starts etcd and the control plane
// again and sets the phase Running.
func (d *unfreezeCluster) Handle(params operations.UnfreezeClusterParams, principal *models.Principal) middleware.Responder {
	kluster, err := editCluster(d.Kubernikus.KubernikusV1().Klusters(d.Namespace), principal, params.Name, func(kluster *v1.Kluster) error {
		switch kluster.Status.Phase {
		case models.KlusterPhaseUnfreezing:
			return nil // nothing to change
		case models.KlusterPhaseFreezing, models.KlusterPhaseFrozen:
		default:
			return newConflict("Cluster is not frozen")
		}
		if kluster.HandedOver() {
			return newConflict("Cluster was handed over and can't be unfrozen")
		}
		kluster.Status.Phase = models.KlusterPhaseUnfreezing
		return nil
	})
	if err != nil {
		d.Logger.Log("msg", "Failed to unfreeze cluster", "kluster", qualifiedName(params.Name, principal.Account), "err", err)
		return errorResponseFor(&operations.UnfreezeClusterDefault{}, err)
	}

	return operations.NewUnfreezeClusterAccepted().WithPayload(klusterFromCRD(kluster))
}
