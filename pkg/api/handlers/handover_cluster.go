package handlers

import (
	"github.com/go-openapi/runtime/middleware"

	"github.com/sapcc/kubernikus/pkg/api"
	"github.com/sapcc/kubernikus/pkg/api/models"
	"github.com/sapcc/kubernikus/pkg/api/rest/operations"
	v1 "github.com/sapcc/kubernikus/pkg/apis/kubernikus/v1"
)

func NewHandoverCluster(rt *api.Runtime) operations.HandoverClusterHandler {
	return &handoverCluster{rt}
}

type handoverCluster struct {
	*api.Runtime
}

// Handle marks a frozen kluster as handed over to another control plane. This can't be
// undone: the kluster can't be unfrozen any more, and terminating it keeps its volumes,
// load balancers and volume snapshots.
func (d *handoverCluster) Handle(params operations.HandoverClusterParams, principal *models.Principal) middleware.Responder {
	kluster, err := editCluster(d.Kubernikus.KubernikusV1().Klusters(d.Namespace), principal, params.Name, func(kluster *v1.Kluster) error {
		if kluster.Status.Phase != models.KlusterPhaseFrozen {
			return newConflict("Cluster can be handed over in state %s only", models.KlusterPhaseFrozen)
		}
		if kluster.Status.Freeze == nil || kluster.Status.Freeze.Snapshot == "" {
			return newConflict("Cluster has no final snapshot")
		}
		kluster.Status.Freeze.HandedOver = true
		return nil
	})
	if err != nil {
		d.Logger.Log("msg", "Failed to hand over cluster", "kluster", qualifiedName(params.Name, principal.Account), "err", err)
		return errorResponseFor(&operations.HandoverClusterDefault{}, err)
	}

	return operations.NewHandoverClusterOK().WithPayload(klusterFromCRD(kluster))
}
