/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/kubernetes-csi/external-attacher/v4/pkg/attacher"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	v1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/strategicpatch"
	coreapply "k8s.io/client-go/applyconfigurations/core/v1"
	coreinformers "k8s.io/client-go/informers/core/v1"
	storageinformers "k8s.io/client-go/informers/storage/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog/v2"
)

type lockedSet struct {
	mu  sync.Mutex
	set sets.Set[string]
}

type nodeCSIHandler struct {
	driverName string
	client     kubernetes.Interface
	provider   attacher.NodeInfoProvider
	recorder   record.EventRecorderLogger
	timeout    time.Duration // zero if unbounded

	resolver  volumeSourceResolver
	vaIndexer cache.TypedIndexer[*storagev1.VolumeAttachment]
	synced    []cache.DoneChecker

	processingVolumes sync.Map // map[string]*lockedSet
}

func NewNodeCSIHandler(
	driverName string,
	client kubernetes.Interface,
	provider attacher.NodeInfoProvider,
	timeout time.Duration,
	recorder record.EventRecorderLogger,
	vaInformer storageinformers.VolumeAttachmentIndexInformer,
	pvInformer coreinformers.PersistentVolumeInformer,
	translator AttacherCSITranslator,
) *nodeCSIHandler {
	err := vaInformer.AddTypedIndexers(cache.TypedIndexers[*storagev1.VolumeAttachment]{
		VA_NODE_NAME_INDEX: func(va *storagev1.VolumeAttachment) ([]string, error) {
			return []string{va.Spec.Attacher + "/" + va.Spec.NodeName}, nil
		},
	})
	if err != nil {
		panic(err)
	}
	return &nodeCSIHandler{
		driverName: driverName,
		client:     client,
		provider:   provider,
		recorder:   recorder,
		timeout:    timeout,
		vaIndexer:  vaInformer.GetTypedIndexer(),
		synced:     []cache.DoneChecker{vaInformer.HasSyncedChecker(), pvInformer.Informer().HasSyncedChecker()},
		resolver: volumeSourceResolver{
			pvLister:   pvInformer.Lister(),
			translator: translator,
		},
	}
}

const VA_NODE_NAME_INDEX = "va-node-name"

func (h *nodeCSIHandler) vaNodeNameIndexKey(nodeName string) string {
	return h.driverName + "/" + nodeName
}

func (h *nodeCSIHandler) HasSyncedCheckers() []cache.DoneChecker {
	return h.synced
}

func (h *nodeCSIHandler) SyncNode(ctx context.Context, csiNode *storagev1.CSINode, nodeID string, curDriver *storagev1.CSINodeDriver) error {
	logger := klog.FromContext(ctx)
	nodeName := csiNode.Name

	drivers := slices.Clone(csiNode.Spec.Drivers)
	i := slices.IndexFunc(drivers, func(d storagev1.CSINodeDriver) bool {
		return d.Name == h.driverName
	})
	if i < 0 {
		i = len(drivers)
		drivers = append(drivers, storagev1.CSINodeDriver{})
	}
	driver := &drivers[i]
	if curDriver == nil {
		*driver = storagev1.CSINodeDriver{
			Name:   h.driverName,
			NodeID: nodeID,
		}
	}

	nodeInfo, unmanagedSummary, err := h.queryNodeInfo(ctx, logger, nodeName, driver)
	if err != nil {
		return err
	}

	fieldManager := "external-attacher/" + h.driverName

	if curDriver != nil {
		// Renewing an existing entry: skip the write if nothing changed
		if apiequality.Semantic.DeepEqual(driver, curDriver) {
			logger.V(4).Info("CSINode driver entry is up to date")
			return nil
		}
	} else { // Only update Node when registering, matching kubelet
		node, err := h.client.CoreV1().Nodes().Get(ctx, nodeName, v1.GetOptions{})
		if err != nil {
			return fmt.Errorf("get Node: %w", err)
		}

		if !slices.ContainsFunc(csiNode.OwnerReferences, func(r v1.OwnerReference) bool {
			return r.Kind == "Node" && r.UID == node.UID
		}) {
			return fmt.Errorf("CSINode is not owned by this Node (uid: %s)", node.UID)
		}

		segments := nodeInfo.AccessibleTopology.GetSegments()
		for k, v := range segments {
			if curVal, exists := node.Labels[k]; exists && curVal != v {
				return fmt.Errorf("detected topology value collision: driver reported %q:%q but existing label is %q:%q", k, v, k, curVal)
			}
		}
		driver.TopologyKeys = slices.Sorted(maps.Keys(segments))
		// Unlike kubelet, here we use SSA, which can remove a label if it is solely owned by us.
		// Not forced apply, we don't overwrite different values. SSA conflict check replaces WithResourceVersion.
		// No dirty check, we always apply to prune removed segments,
		// and add ourselves as manager of existing labels with the same value.
		// WithUID prevents accidentally creating a new Node.
		_, err = h.client.CoreV1().Nodes().Apply(ctx,
			coreapply.Node(nodeName).WithUID(node.UID).WithLabels(segments),
			v1.ApplyOptions{FieldManager: fieldManager})
		if err != nil {
			return fmt.Errorf("apply Node labels: %w", err)
		}
	}

	oldCSINode := *csiNode
	// inject RV in the patch, protect from concurrent driver unregistration from kubelet
	oldCSINode.ObjectMeta.ResourceVersion = ""
	oldData, err := json.Marshal(&oldCSINode)
	if err != nil {
		return fmt.Errorf("marshal old CSINode: %w", err)
	}

	newCSINode := *csiNode
	newCSINode.Spec.Drivers = drivers
	newData, err := json.Marshal(&newCSINode)
	if err != nil {
		return fmt.Errorf("marshal new CSINode: %w", err)
	}

	patch, err := strategicpatch.CreateTwoWayMergePatch(oldData, newData, storagev1.CSINode{})
	if err != nil {
		return fmt.Errorf("create CSINode patch: %w", err)
	}

	_, err = h.client.StorageV1().CSINodes().Patch(ctx, nodeName, types.StrategicMergePatchType, patch,
		v1.PatchOptions{FieldManager: fieldManager})
	if err != nil {
		if apierrs.IsConflict(err) {
			logger.V(2).Info("Conflicting update CSINode, wait for another event")
			return nil
		}
		return fmt.Errorf("apply CSINode: %w", err)
	}
	logger.V(3).Info("CSI driver applied", "driver", driver)
	reason := "CSINodeInfoUpdated"
	verb := "Updated"
	if curDriver == nil {
		reason = "CSINodeRegistered"
		verb = "Registered"
	}
	h.recorder.WithLogger(logger).Eventf(csiNode, corev1.EventTypeNormal, reason,
		"%s CSINode driver %q: %s", verb, h.driverName, describeDriver(driver, unmanagedSummary))
	return nil
}

func describeDriver(driver *storagev1.CSINodeDriver, unmanagedSummary string) string {
	count := "unlimited"
	if driver.Allocatable != nil && driver.Allocatable.Count != nil {
		count = fmt.Sprintf("%d", *driver.Allocatable.Count)
	}
	desc := fmt.Sprintf("nodeID=%q, topologyKeys=%v, allocatableCount=%s", driver.NodeID, driver.TopologyKeys, count)
	if unmanagedSummary != "" {
		desc += ", unmanagedVolumes=" + unmanagedSummary
	}
	return desc
}

const (
	maxUnmanagedVolumesInEvent = 16
	// Keep the list short to leave room for other fields in the event message.
	maxUnmanagedVolumesBytes = 512
)

func formatUnmanagedVolumes(volumeIDs []string) string {
	if len(volumeIDs) == 0 {
		return ""
	}
	listed := make([]string, 0, maxUnmanagedVolumesInEvent)
	listedBytes := 0
	for _, id := range volumeIDs {
		if len(listed) >= maxUnmanagedVolumesInEvent {
			break
		}
		added := len(id)
		if listedBytes+added > maxUnmanagedVolumesBytes {
			break
		}
		listed = append(listed, id)
		listedBytes += added
	}

	result := fmt.Sprint(listed)
	if remaining := len(volumeIDs) - len(listed); remaining > 0 {
		result += fmt.Sprintf(" (%d more)", remaining)
	}
	return result
}

func (h *nodeCSIHandler) queryNodeInfo(ctx context.Context, logger klog.Logger, nodeName string, driver *storagev1.CSINodeDriver) (
	*csi.ControllerGetNodeInfoResponse, string, error) {

	nodeID := driver.NodeID
	processing := &lockedSet{set: sets.New[string]()}
	h.processingVolumes.Store(nodeID, processing)
	defer h.processingVolumes.Delete(nodeID)

	csiVolumes, err := h.getManagedVolumes(logger, nodeName, nodeID)
	if err != nil {
		return nil, "", err
	}

	nodeInfo, err := h.getNodeInfo(ctx, nodeID)
	if err != nil {
		return nil, "", fmt.Errorf("call ControllerGetNodeInfo: %w", err)
	}

	var unmanagedSummary string
	if nodeInfo.MaxVolumesPerNode > 0 {
		var unmanagedVolumes []string
		maxVolumes := nodeInfo.MaxVolumesPerNode
		if len(nodeInfo.PublishedVolumes) > 0 {
			// Include the volumes that is just detached during the CSI RPC call
			processing.mu.Lock()
			csiVolumes = csiVolumes.Union(processing.set)
			processing.mu.Unlock()

			for _, vol := range nodeInfo.PublishedVolumes {
				if !csiVolumes.Has(vol.VolumeId) {
					logger.V(5).Info("Unmanaged volume", "volumeId", vol.VolumeId)
					unmanagedVolumes = append(unmanagedVolumes, vol.VolumeId)
					maxVolumes--
				}
			}
		}
		if maxVolumes > math.MaxInt32 {
			logger.Info("Remaining volume attachment limit exceeds max supported value, truncating", "maxVolumesPerNode", nodeInfo.MaxVolumesPerNode, "remaining", maxVolumes, "limit", math.MaxInt32)
			maxVolumes = math.MaxInt32
		}
		// Publish the remaining capacity. 0 means "no volume can be attached", not unlimited:
		// the scheduler distinguishes an unset Count (unbounded) from a Count of 0.
		count := int32(max(maxVolumes, 0))
		driver.Allocatable = &storagev1.VolumeNodeResources{Count: &count}
		if len(unmanagedVolumes) > 0 {
			slices.Sort(unmanagedVolumes)
			unmanagedSummary = formatUnmanagedVolumes(unmanagedVolumes)
			logger.V(3).Info("Adjusted volume attachment limit for unmanaged volumes",
				"maxVolumesPerNode", nodeInfo.MaxVolumesPerNode,
				"unmanagedVolumeCount", len(unmanagedVolumes),
				"allocatableCount", count,
				"unmanagedVolumes", unmanagedSummary)
		}
	} else {
		// No limit, clear to nil
		driver.Allocatable = nil
	}
	return nodeInfo, unmanagedSummary, nil
}

// getNodeInfo calls ControllerGetNodeInfo, bounded by the configured node timeout.
func (h *nodeCSIHandler) getNodeInfo(ctx context.Context, nodeID string) (*csi.ControllerGetNodeInfoResponse, error) {
	if h.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, h.timeout)
		defer cancel()
	}
	return h.provider.GetNodeInfo(ctx, nodeID)
}

// Gather all the external-attacher managed volumes.
func (h *nodeCSIHandler) getManagedVolumes(logger klog.Logger, nodeName, nodeID string) (sets.Set[string], error) {
	vas, err := h.vaIndexer.ByTypedIndex(VA_NODE_NAME_INDEX, h.vaNodeNameIndexKey(nodeName))
	if err != nil {
		return nil, fmt.Errorf("get VAs from indexer: %w", err)
	}
	csiVolumes := make(sets.Set[string], len(vas))
	for _, va := range vas {
		src, err := h.resolver.resolve(logger, va)
		if err != nil {
			logger.V(5).Info("resolve source for VA failed", "err", err, "VolumeAttachment", klog.KObj(va))
			continue
		}
		handle, err := h.resolver.attachedVolumeID(src, nodeID)
		if err != nil {
			logger.Error(err, "Failed to repair volume handle", "volumeHandle", src.spec.CSI.VolumeHandle)
			handle = src.spec.CSI.VolumeHandle
		}
		csiVolumes.Insert(handle)
	}
	return csiVolumes, nil
}

func (h *nodeCSIHandler) RecordProcessing(nodeID, volumeID string) {
	processing, ok := h.processingVolumes.Load(nodeID)
	if ok {
		processing := processing.(*lockedSet)
		processing.mu.Lock()
		defer processing.mu.Unlock()
		processing.set.Insert(volumeID)
	}
}
