package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	apps_v1 "k8s.io/api/apps/v1"
	api_v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta_v1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/sapcc/kubernikus/pkg/api/models"
	v1 "github.com/sapcc/kubernikus/pkg/apis/kubernikus/v1"
	"github.com/sapcc/kubernikus/pkg/util"
	etcd_util "github.com/sapcc/kubernikus/pkg/util/etcd"
	utils_pod "github.com/sapcc/kubernikus/pkg/util/pod"
	waitutil "github.com/sapcc/kubernikus/pkg/util/wait"
)

const (
	// FrozenReplicasAnnotation holds the replicas a deployment had before a freeze scaled it to 0.
	FrozenReplicasAnnotation = "kubernikus.cloud.sap/frozen-replicas"

	freezeRecheckInterval = 10 * time.Second
	finalSnapshotTimeout  = 5 * time.Minute
	snapshotCheckTimeout  = 1 * time.Minute
)

// freezeComponents are the control plane deployments that a freeze stops before the final
// snapshot. The apiserver and dex write to etcd; the others need the apiserver.
var freezeComponents = []string{"apiserver", "dex", "dashboard", "scheduler", "cmanager", "ccmanager", "csi"}

// etcdBackupClient talks to the backup sidecars in the cluster, never through a proxy.
var etcdBackupClient = func() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &http.Client{Transport: transport}
}()

// etcdSnapshot is the part of a snapshot description of the etcd backup sidecar that is used here.
type etcdSnapshot struct {
	Kind         string `json:"kind"`
	SnapName     string `json:"snapName"`
	LastRevision int64  `json:"lastRevision"`
}

type etcdLatestSnapshots struct {
	FullSnapshot   *etcdSnapshot  `json:"fullSnapshot"`
	DeltaSnapshots []etcdSnapshot `json:"deltaSnapshots"`
}

// freezeKluster stops a kluster at a final etcd snapshot. Each call derives the next step from
// the live state, so that a failed or interrupted step is repeated:
//
//  1. The kluster has no nodes and no volume attachments left (checked while its apiserver runs).
//  2. The control plane except etcd is scaled to 0, with its replicas kept in an annotation.
//  3. Their pods are gone and etcd is ready.
//  4. The backup sidecar takes a final full snapshot, and no delta snapshot follows it.
//  5. status.freeze records the snapshot, etcd is scaled to 0, and its pod is gone.
//  6. The phase changes to Frozen.
//
// While it waits, status.freeze.message says what for.
func (op *GroundControl) freezeKluster(kluster *v1.Kluster) error {
	etcd, err := op.controlPlaneDeployment(kluster, "etcd")
	if err != nil {
		return err
	}
	if etcd == nil {
		return op.freezeFailed(kluster, fmt.Errorf("etcd deployment %s-etcd not found", kluster.GetName()))
	}

	if kluster.Status.Freeze == nil || kluster.Status.Freeze.Snapshot == "" {
		if isFrozen(etcd) {
			// etcd stops only after the snapshot is recorded: the cache lags behind
			op.requeueAfter(kluster, freezeRecheckInterval)
			return nil
		}

		// 1.
		apiserver, err := op.controlPlaneDeployment(kluster, "apiserver")
		if err != nil {
			return err
		}
		if apiserver != nil && !isFrozen(apiserver) {
			nodes, attachments, err := op.nodesAndVolumeAttachments(kluster)
			if err != nil {
				return op.freezeFailed(kluster, fmt.Errorf("can't list the nodes: %w", err))
			}
			if nodes > 0 || attachments > 0 {
				return op.freezeWaiting(kluster, fmt.Sprintf("waiting for %d nodes and %d volume attachments to be gone", nodes, attachments))
			}
		}

		// 2.
		stopping := 0
		for _, component := range freezeComponents {
			deployment, err := op.controlPlaneDeployment(kluster, component)
			if err != nil {
				return err
			}
			if deployment == nil {
				continue
			}
			if err := op.scaleDownForFreeze(deployment); err != nil {
				return err
			}
			pods, err := op.deploymentPods(deployment)
			if err != nil {
				return err
			}
			stopping += len(pods)
		}

		// 3.
		if stopping > 0 {
			return op.freezeWaiting(kluster, fmt.Sprintf("waiting for %d control plane pods to stop", stopping))
		}
		ready, err := op.etcdReady(etcd)
		if err != nil {
			return err
		}
		if !ready {
			return op.freezeWaiting(kluster, "waiting for etcd to be ready")
		}

		// 4.
		snapshot, err := op.takeFinalSnapshot(kluster)
		if err != nil {
			return op.freezeFailed(kluster, err)
		}

		// 5.
		recorded, err := op.updateFreezeStatus(kluster, func(status *models.FreezeStatus) {
			status.Snapshot = snapshot.SnapName
			status.Revision = snapshot.LastRevision
			status.Container = etcd_util.DefaultStorageContainer(kluster)
			status.TakenAt = time.Now().UTC().Format(time.RFC3339)
			status.Message = ""
		})
		if err != nil || !recorded {
			return err
		}
		op.Recorder.Eventf(kluster, api_v1.EventTypeNormal, "FinalSnapshot", "Final etcd snapshot %s taken at revision %d", snapshot.SnapName, snapshot.LastRevision)
		waitutil.WaitForKluster(kluster, op.klusterInformer.Informer().GetIndexer(), func(k *v1.Kluster) (bool, error) {
			return k.Status.Freeze != nil && k.Status.Freeze.Snapshot == snapshot.SnapName, nil
		})
	}

	if err := op.scaleDownForFreeze(etcd); err != nil {
		return err
	}
	pods, err := op.deploymentPods(etcd)
	if err != nil {
		return err
	}
	if len(pods) > 0 {
		op.requeueAfter(kluster, freezeRecheckInterval)
		return nil
	}

	// 6.
	return op.transitionPhase(kluster, models.KlusterPhaseFreezing, models.KlusterPhaseFrozen, func(k *v1.Kluster) {
		if k.Status.Freeze != nil {
			k.Status.Freeze.Message = ""
		}
	})
}

// unfreezeKluster starts a frozen kluster again: etcd first, then the rest of the control plane
// with the replicas it had before the freeze. When all of it is ready, status.freeze is cleared
// and the phase changes to Running. This also ends a freeze that hasn't finished.
func (op *GroundControl) unfreezeKluster(kluster *v1.Kluster) error {
	etcd, err := op.controlPlaneDeployment(kluster, "etcd")
	if err != nil {
		return err
	}
	if etcd != nil {
		if etcd, err = op.scaleUpAfterFreeze(etcd); err != nil {
			return err
		}
		ready, err := op.etcdReady(etcd)
		if err != nil {
			return err
		}
		if !ready {
			op.requeueAfter(kluster, freezeRecheckInterval)
			return nil
		}
	}

	allReady := true
	for _, component := range freezeComponents {
		deployment, err := op.controlPlaneDeployment(kluster, component)
		if err != nil {
			return err
		}
		if deployment == nil {
			continue
		}
		if deployment, err = op.scaleUpAfterFreeze(deployment); err != nil {
			return err
		}
		ready, err := op.deploymentReady(deployment)
		if err != nil {
			return err
		}
		allReady = allReady && ready
	}
	if !allReady {
		op.requeueAfter(kluster, freezeRecheckInterval)
		return nil
	}

	return op.transitionPhase(kluster, models.KlusterPhaseUnfreezing, models.KlusterPhaseRunning, func(k *v1.Kluster) {
		k.Status.Freeze = nil
	})
}

// takeFinalSnapshot has the kluster's backup sidecar take a full snapshot and checks that it
// is the newest one, without delta snapshots after it.
func (op *GroundControl) takeFinalSnapshot(kluster *v1.Kluster) (*etcdSnapshot, error) {
	endpoint := op.etcdBackupEndpoint(kluster)

	var full etcdSnapshot
	if err := getJSON(endpoint+"/snapshot/full", finalSnapshotTimeout, &full); err != nil {
		return nil, fmt.Errorf("final snapshot failed: %w", err)
	}
	if full.SnapName == "" {
		return nil, fmt.Errorf("final snapshot failed: the backup sidecar returned no snapshot name")
	}

	var latest etcdLatestSnapshots
	if err := getJSON(endpoint+"/snapshot/latest", snapshotCheckTimeout, &latest); err != nil {
		return nil, fmt.Errorf("can't check the final snapshot %s: %w", full.SnapName, err)
	}
	if latest.FullSnapshot == nil || latest.FullSnapshot.SnapName != full.SnapName || len(latest.DeltaSnapshots) > 0 {
		return nil, fmt.Errorf("etcd changed after the final snapshot %s", full.SnapName)
	}
	return &full, nil
}

// etcdBackupEndpoint returns the URL of the kluster's etcd backup sidecar.
func (op *GroundControl) etcdBackupEndpoint(kluster *v1.Kluster) string {
	if op.etcdBackupURL != nil {
		return op.etcdBackupURL(kluster)
	}
	return fmt.Sprintf("http://%s-etcd.%s:8080", kluster.GetName(), kluster.GetNamespace())
}

func getJSON(url string, timeout time.Duration, v interface{}) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	response, err := etcdBackupClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()

	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK {
		message := strings.TrimSpace(string(body))
		if len(message) > 200 {
			message = message[:200]
		}
		return fmt.Errorf("%s: %s", response.Status, message)
	}
	return json.Unmarshal(body, v)
}

// nodesAndVolumeAttachments counts the nodes and volume attachments in the kluster. Its volumes
// are detached only when no volume attachment is left.
func (op *GroundControl) nodesAndVolumeAttachments(kluster *v1.Kluster) (int, int, error) {
	client, err := op.Clients.Satellites.ClientFor(kluster)
	if err != nil {
		return 0, 0, err
	}
	nodes, err := client.CoreV1().Nodes().List(context.TODO(), meta_v1.ListOptions{})
	if err != nil {
		return 0, 0, err
	}
	attachments, err := client.StorageV1().VolumeAttachments().List(context.TODO(), meta_v1.ListOptions{})
	if err != nil {
		return 0, 0, err
	}
	return len(nodes.Items), len(attachments.Items), nil
}

// controlPlaneDeployment returns the kluster's deployment of the component, or nil if it doesn't have one.
func (op *GroundControl) controlPlaneDeployment(kluster *v1.Kluster, component string) (*apps_v1.Deployment, error) {
	deployment, err := op.Clients.Kubernetes.AppsV1().Deployments(kluster.GetNamespace()).Get(context.TODO(), kluster.GetName()+"-"+component, meta_v1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	return deployment, err
}

func isFrozen(deployment *apps_v1.Deployment) bool {
	_, frozen := deployment.Annotations[FrozenReplicasAnnotation]
	return frozen
}

// scaleDownForFreeze scales the deployment to 0 and keeps its replicas in an annotation, in one update.
func (op *GroundControl) scaleDownForFreeze(deployment *apps_v1.Deployment) error {
	if isFrozen(deployment) {
		return nil
	}
	replicas := deploymentReplicas(deployment)
	deployment = deployment.DeepCopy()
	if deployment.Annotations == nil {
		deployment.Annotations = map[string]string{}
	}
	deployment.Annotations[FrozenReplicasAnnotation] = strconv.Itoa(int(replicas))
	zero := int32(0)
	deployment.Spec.Replicas = &zero
	_, err := op.Clients.Kubernetes.AppsV1().Deployments(deployment.Namespace).Update(context.TODO(), deployment, meta_v1.UpdateOptions{})
	return err
}

// scaleUpAfterFreeze gives the deployment back the replicas from its annotation and removes the annotation.
func (op *GroundControl) scaleUpAfterFreeze(deployment *apps_v1.Deployment) (*apps_v1.Deployment, error) {
	value, frozen := deployment.Annotations[FrozenReplicasAnnotation]
	if !frozen {
		return deployment, nil
	}
	replicas, err := strconv.ParseInt(value, 10, 32)
	if err != nil || replicas < 0 {
		return nil, fmt.Errorf("invalid annotation %s=%q on deployment %s", FrozenReplicasAnnotation, value, deployment.Name)
	}
	deployment = deployment.DeepCopy()
	delete(deployment.Annotations, FrozenReplicasAnnotation)
	r := int32(replicas)
	deployment.Spec.Replicas = &r
	return op.Clients.Kubernetes.AppsV1().Deployments(deployment.Namespace).Update(context.TODO(), deployment, meta_v1.UpdateOptions{})
}

// deploymentPods returns the deployment's pods, terminating ones included.
func (op *GroundControl) deploymentPods(deployment *apps_v1.Deployment) ([]*api_v1.Pod, error) {
	selector, err := meta_v1.LabelSelectorAsSelector(deployment.Spec.Selector)
	if err != nil {
		return nil, err
	}
	return op.podInformer.Lister().Pods(deployment.Namespace).List(selector)
}

// deploymentReady reports whether the deployment has a ready pod for each replica. A deployment
// with 0 replicas is ready: a component that was scaled to 0 before the freeze stays at 0.
func (op *GroundControl) deploymentReady(deployment *apps_v1.Deployment) (bool, error) {
	pods, err := op.deploymentPods(deployment)
	if err != nil {
		return false, err
	}
	ready := 0
	for _, pod := range pods {
		if pod.DeletionTimestamp == nil && utils_pod.IsPodReady(pod) {
			ready++
		}
	}
	return ready >= int(deploymentReplicas(deployment)), nil
}

// etcdReady reports whether etcd has at least one replica and all of them are ready: the final
// snapshot and the rest of the control plane need it running.
func (op *GroundControl) etcdReady(etcd *apps_v1.Deployment) (bool, error) {
	if deploymentReplicas(etcd) < 1 {
		return false, nil
	}
	return op.deploymentReady(etcd)
}

// deploymentReplicas returns the deployment's replicas, 1 if unset as in the API's default.
func deploymentReplicas(deployment *apps_v1.Deployment) int32 {
	if deployment.Spec.Replicas == nil {
		return 1
	}
	return *deployment.Spec.Replicas
}

// freezeWaiting records what the freeze waits for and checks again later.
func (op *GroundControl) freezeWaiting(kluster *v1.Kluster, message string) error {
	op.requeueAfter(kluster, freezeRecheckInterval)
	return op.setFreezeMessage(kluster, message)
}

// freezeFailed records the error and returns it, so that the step is retried with backoff.
func (op *GroundControl) freezeFailed(kluster *v1.Kluster, err error) error {
	if setErr := op.setFreezeMessage(kluster, err.Error()); setErr != nil {
		op.Logger.Log("msg", "failed to record the freeze message", "kluster", kluster.GetName(), "err", setErr)
	}
	return err
}

func (op *GroundControl) setFreezeMessage(kluster *v1.Kluster, message string) error {
	if kluster.Status.Freeze != nil && kluster.Status.Freeze.Message == message {
		return nil
	}
	_, err := op.updateFreezeStatus(kluster, func(status *models.FreezeStatus) {
		status.Message = message
	})
	return err
}

// updateFreezeStatus changes status.freeze if the kluster is still Freezing. It reports whether it did.
func (op *GroundControl) updateFreezeStatus(kluster *v1.Kluster, update func(*models.FreezeStatus)) (bool, error) {
	updated := false
	err := op.updateKluster(kluster, func(k *v1.Kluster) error {
		updated = false
		if k.Status.Phase != models.KlusterPhaseFreezing {
			return util.ErrKlusterNotUpdated
		}
		if k.Status.Freeze == nil {
			k.Status.Freeze = &models.FreezeStatus{}
		}
		update(k.Status.Freeze)
		updated = true
		return nil
	})
	return updated && err == nil, err
}

// transitionPhase changes the phase if the kluster is still in phase from, so that it never
// undoes a phase change by the API, like an unfreeze during a freeze.
func (op *GroundControl) transitionPhase(kluster *v1.Kluster, from, to models.KlusterPhase, update func(*v1.Kluster)) error {
	changed := false
	err := op.updateKluster(kluster, func(k *v1.Kluster) error {
		changed = false
		if k.Status.Phase != from {
			return util.ErrKlusterNotUpdated
		}
		k.Status.Phase = to
		update(k)
		changed = true
		return nil
	})
	if err != nil || !changed {
		return err
	}
	op.Recorder.Eventf(kluster, api_v1.EventTypeNormal, string(to), "%s kluster", to)
	//Wait for up to 5 seconds for the local cache to reflect the phase change
	waitutil.WaitForKluster(kluster, op.klusterInformer.Informer().GetIndexer(), func(k *v1.Kluster) (bool, error) {
		return k.Status.Phase == to, nil
	})
	return nil
}

func (op *GroundControl) requeueAfter(kluster *v1.Kluster, after time.Duration) {
	op.queue.AddAfter(kluster.GetNamespace()+"/"+kluster.GetName(), after)
}
