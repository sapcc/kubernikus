package v1

import (
	"fmt"
	"net"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/sapcc/kubernikus/pkg/api/models"
	"github.com/sapcc/kubernikus/pkg/util/ip"
)

var TerminationProtectionAnnotationKey = "kubernikus.cloud.sap/termination-protection"
var RotateCAAnnotation = "kubernikus.cloud.sap/rotate-ca"

// KubeletServingCertificatesAnnotationKey enables serverTLSBootstrap in the kubelet config of new nodes.
// Requires a kubelet-serving CSR approver running in the kluster.
var KubeletServingCertificatesAnnotationKey = "kubernikus.cloud.sap/kubelet-serving-certificates"

// +genclient
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

type Kluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata"`
	Spec              models.KlusterSpec   `json:"spec"`
	Status            models.KlusterStatus `json:"status,omitempty"`
}

// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object

type KlusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata"`
	Items           []Kluster `json:"items"`
}

func (spec Kluster) Account() string {
	return spec.Labels["account"]
}

func (spec Kluster) ApiServiceIP() (net.IP, error) {
	_, ipnet, err := net.ParseCIDR(spec.Spec.ServiceCIDR)
	if err != nil {
		return nil, fmt.Errorf("failed to parse service CIDR: %s", err)
	}
	ip, err := ip.GetIndexedIP(ipnet, 1)
	if err != nil {
		return nil, err
	}
	return ip, nil

}

func (k *Kluster) NeedsFinalizer(finalizer string) bool {
	if k.DeletionTimestamp != nil {
		// already deleted. do not add another finalizer anymore
		return false
	}

	for _, f := range k.Finalizers {
		if f == finalizer {
			// Finalizer is already present, nothing to do
			return false
		}
	}

	return true
}

func (k *Kluster) HasFinalizer(finalizer string) bool {
	if k.DeletionTimestamp == nil {
		// not deleted. do not remove finalizers at this time
		return false
	}

	for _, f := range k.Finalizers {
		if f == finalizer {
			// Finalizer is already present
			return true
		}
	}

	return false
}

func (k *Kluster) AddFinalizer(finalizer string) {
	if k.NeedsFinalizer(finalizer) {
		k.Finalizers = append(k.Finalizers, finalizer)
	}
}

func (k *Kluster) RemoveFinalizer(finalizer string) {
	if k.HasFinalizer(finalizer) {
		for i, f := range k.Finalizers {
			if f == finalizer {
				k.Finalizers = append(k.Finalizers[:i], k.Finalizers[i+1:]...)
				break
			}
		}
	}
}

func (k *Kluster) Disabled() bool {
	return k.Status.MigrationsPending
}

func (k *Kluster) TerminationProtection() bool {
	return k.Annotations[TerminationProtectionAnnotationKey] != ""
}

// InFreeze reports whether the kluster is being frozen, is frozen or is being unfrozen.
// Its control plane can be scaled down in these phases.
func (k *Kluster) InFreeze() bool {
	switch k.Status.Phase {
	case models.KlusterPhaseFreezing, models.KlusterPhaseFrozen, models.KlusterPhaseUnfreezing:
		return true
	}
	return false
}

// HandedOver reports whether the frozen kluster was handed over to another control plane.
// Its volumes, load balancers and volume snapshots are used there now.
func (k *Kluster) HandedOver() bool {
	return k.Status.Freeze != nil && k.Status.Freeze.HandedOver
}

func (k *Kluster) KubeletServingCertificates() bool {
	return strings.EqualFold(strings.TrimSpace(k.Annotations[KubeletServingCertificatesAnnotationKey]), "true")
}

func (k *Kluster) ClusterCIDR() string {
	if k.Spec.ClusterCIDR == nil {
		return ""
	}
	return *k.Spec.ClusterCIDR
}

func (k *Kluster) CARotation() bool {
	return k.Annotations[RotateCAAnnotation] == "true"
}
