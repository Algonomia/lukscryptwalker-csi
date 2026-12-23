package driver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/lukscryptwalker-csi/pkg/asynclog"
	"github.com/lukscryptwalker-csi/pkg/luks"
	"github.com/lukscryptwalker-csi/pkg/rclone"
	"github.com/lukscryptwalker-csi/pkg/secrets"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	"k8s.io/klog"
)

// Constants
const (
	DefaultLocalPath = "/opt/local-path-provisioner"
	// DefaultKubeletRoot is the conventional kubelet root, and the fallback
	// when it cannot be resolved in the host namespace.
	DefaultKubeletRoot = "/var/lib/kubelet"
)

// NodeServer implements the CSI Node service
type NodeServer struct {
	csi.UnimplementedNodeServer
	driver         *Driver
	luksManager    *luks.LUKSManager
	clientset      kubernetes.Interface
	secretsManager *secrets.SecretsManager
	s3SyncMgr      *S3SyncManager
	recorder       record.EventRecorder

	// lastNodeGetInfo (unix nanos): kubelet calls NodeGetInfo only while
	// (re-)registering the plugin, so this is the registration heartbeat.
	lastNodeGetInfo atomic.Int64
	// regUnhealthy tracks the last registration-health state for
	// transition-only event emission.
	regUnhealthy atomic.Bool
	// strandedRetry (volumeID → time.Time) floors how often the stranded-upload
	// recovery re-attempts one volume.
	strandedRetry sync.Map
	// vfsProbesInFlight caps the zombie-mount readdir probe at one goroutine
	// per mount path, so a wedged FUSE can't leak one on every checker tick.
	// Values are *vfsProbe; see vfsProbeStuckAfter.
	vfsProbesInFlight sync.Map
	// listedSample memoizes rclone's listed-entries count for one checker
	// tick. Checker goroutine only.
	listedSample struct {
		at time.Time
		n  int64
		ok bool
	}
	// zombieVFSStrikes (volumeID → int) counts consecutive ticks on which a
	// live FUSE mount had no VFS registered in rclone.
	zombieVFSStrikes sync.Map
	// statfsProbesInFlight likewise caps the checker's statfs probe: a wedged
	// FUSE blocks statfs in D-state, and an unbounded call freezes the checker.
	statfsProbesInFlight sync.Map
	// mountedAt (volumeID → time.Time) stamps each successful mount, so the
	// checker can report how long a mount that vanished had been up.
	mountedAt sync.Map
	// reconcileAttempts (volumeID → reconcileAttempt) backs off repair that
	// does not hold, so a permanent fault cannot become a remount treadmill.
	reconcileAttempts sync.Map
	// consumerRestartTimes (volumeID → time.Time) rate-limits destructive
	// consumer recovery so a reconcile loop can never kill pods repeatedly.
	consumerRestartTimes sync.Map
	// logStalled tracks whether we have already reported that log output is
	// blocked, so the stall is announced once rather than every minute.
	logStalled atomic.Bool
	// cacheUnencrypted tracks whether we have already reported that the VFS
	// cache lost its encrypted mount, so it is announced once, not every minute.
	cacheUnencrypted atomic.Bool
}

// NewNodeServer creates a new NodeServer instance
func NewNodeServer(d *Driver) *NodeServer {
	clientset := initializeKubernetesClient()

	ns := &NodeServer{
		driver:         d,
		luksManager:    luks.NewLUKSManager(),
		clientset:      clientset,
		secretsManager: secrets.NewSecretsManager(clientset),
		s3SyncMgr:      NewS3SyncManager(),
	}

	if clientset != nil {
		broadcaster := record.NewBroadcaster()
		broadcaster.StartRecordingToSink(&typedcorev1.EventSinkImpl{Interface: clientset.CoreV1().Events("")})
		ns.recorder = broadcaster.NewRecorder(scheme.Scheme, corev1.EventSource{Component: "lukscryptwalker-csi", Host: d.nodeID})
	}

	// Node-only background work. The controller pods construct a NodeServer
	// too (for the gRPC registration), but they have no kubelet mounts, no
	// host namespaces and no volumes to repair: running it there did nothing
	// but log "stale-mount recovery is INACTIVE" every 30s and attempt host
	// operations that can only fail.
	if !d.IsNodeMode() {
		klog.Info("Controller mode: skipping node-only background tasks (mount checker, watchdog, cache cleanup)")
		return ns
	}

	// Continuous resource trend: the only record we have when the process
	// disappears without a panic, a signal, or a kernel OOM entry.
	go ns.runSelfMonitor()

	// Run startup cleanup asynchronously to avoid delaying CSI driver registration
	go func() {
		ns.reportWatchdogActions()
		InstallHostWatchdog()
		abortOrphanedFUSEConnections()
		ns.sweepDeadSessions()
		ns.cleanupStaleS3Mounts()
		ns.cleanupOrphanedVFSCacheDirs()
		ns.cleanupOrphanedVolumes()

		// Periodically check for stale S3 mounts
		ns.runStaleS3MountChecker()
	}()

	return ns
}

// runStaleS3MountChecker periodically checks for and handles stale S3 mounts
func (ns *NodeServer) runStaleS3MountChecker() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	tick := 0
	for range ticker.C {
		// Every 5 minutes, release processes wedged on dead mounts — a stuck
		// predecessor holding our sidecars' ports otherwise blocks pod
		// recovery until a driver restart.
		if tick%10 == 0 {
			abortOrphanedFUSEConnections()
			// A consumer we deleted can wedge in termination and block its
			// StatefulSet ordinal forever; reconcile never revisits it once
			// the mount looks healthy again.
			ns.sweepStuckTerminatingConsumers()
			// A bind stacked over a stale one passes every path-based check,
			// so nothing else on this tick can notice it.
			ns.runWatched("stranded-consumer repair", ns.repairStrandedConsumers)
			// Leaked loop devices and backing files accumulate between restarts.
			ns.runWatched("orphaned-volume GC", ns.cleanupOrphanedVolumes)
			// Every leaked VFS name strands its cache generation on the cache
			// volume; at startup only, a churning volume fills it before the
			// next restart ever gets to sweep.
			ns.runWatched("orphaned VFS-cache GC", ns.cleanupOrphanedVFSCacheDirs)
		}
		tick++
		ns.runWatched("stale-mount checker", ns.cleanupStaleS3Mounts)
		// After the mount checker, so a volume kubelet still stages is repaired
		// in place rather than picked up as stranded.
		ns.runWatched("stranded-upload recovery", ns.recoverStrandedVolumes)
	}
}

// How long background work may run before we dump stacks, then give up on the
// process. Every call it makes is bounded, so exceeding the fatal budget means
// something below us is held forever and only a restart clears it.
const (
	checkerTickStuckAfter = 3 * time.Minute
	checkerTickFatalAfter = 15 * time.Minute
)

// runWatched runs background maintenance, dumping goroutine stacks if it hangs
// and ending the process if it hangs past the fatal budget. A silent freeze is
// the worst outcome: every accessor then parks in uninterruptible sleep.
func (ns *NodeServer) runWatched(name string, work func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		work()
	}()

	select {
	case <-done:
		return
	case <-time.After(checkerTickStuckAfter):
		buf := make([]byte, 1<<20)
		n := runtime.Stack(buf, true)
		// Straight to stderr and bounded: a stuck tick usually comes with a
		// stalled log pipe, which drops queued dumps and would block this watcher.
		asynclog.WriteBounded(os.Stderr, fmt.Sprintf("STUCK-TICK: %s running for %s; goroutine dump follows\n%s\n",
			name, checkerTickStuckAfter, buf[:n]), 10*time.Second)
	}

	select {
	case <-done:
		klog.Warningf("%s finally completed after being reported stuck", name)
	case <-time.After(checkerTickFatalAfter - checkerTickStuckAfter):
		asynclog.WriteBounded(os.Stderr, fmt.Sprintf("FATAL-STUCK-TICK: %s has been stuck for %s; every call it "+
			"makes is individually bounded, so the process is wedged below us. Exiting so kubelet restarts the "+
			"plugin.\n", name, checkerTickFatalAfter), 10*time.Second)
		klog.Errorf("FATAL: %s stuck for %s — exiting so kubelet restarts the plugin", name, checkerTickFatalAfter)
		os.Exit(1)
	}
}

// cleanupOrphanedVolumes removes volume directories for PVs that no longer exist.
// This is needed because we preserve backing files across pod restarts, but they
// should be cleaned up when the PV is actually deleted.
func (ns *NodeServer) cleanupOrphanedVolumes() {
	if ns.clientset == nil {
		klog.Warning("Kubernetes client not available, skipping orphaned volume cleanup")
		return
	}

	localPath := os.Getenv("CSI_LOCAL_PATH")
	if localPath == "" {
		localPath = DefaultLocalPath
	}

	klog.Infof("Checking for orphaned volume directories in %s", localPath)

	entries, err := os.ReadDir(localPath)
	if err != nil {
		if os.IsNotExist(err) {
			klog.V(4).Infof("Local path %s does not exist, no cleanup needed", localPath)
			return
		}
		klog.Warningf("Failed to read local path directory %s: %v", localPath, err)
		return
	}

	ctx := context.Background()
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		volumeID := entry.Name()
		// Skip directories that don't look like PVC IDs
		if !strings.HasPrefix(volumeID, "pvc-") {
			continue
		}

		volumeDir := filepath.Join(localPath, volumeID)

		// Check if this directory belongs to our driver by looking for our backing file
		backingFile := GenerateBackingFilePath(volumeDir, volumeID)
		if _, err := os.Stat(backingFile); os.IsNotExist(err) {
			// No backing file with our naming convention - not our volume
			klog.V(4).Infof("Directory %s has no LUKS backing file, skipping (belongs to another driver)", volumeDir)
			continue
		}

		// Check if PV exists for this volume ID
		pv, err := ns.clientset.CoreV1().PersistentVolumes().Get(ctx, volumeID, metav1.GetOptions{})
		if err == nil {
			// PV exists - verify it's our driver before keeping
			if pv.Spec.CSI != nil && pv.Spec.CSI.Driver == DriverName {
				klog.V(4).Infof("PV %s exists and belongs to our driver, keeping volume directory", volumeID)
			}
			continue
		}

		if !k8serrors.IsNotFound(err) {
			// API error, skip this volume to be safe
			klog.Warningf("Error checking PV %s: %v, skipping cleanup", volumeID, err)
			continue
		}

		// PV not found and backing file exists - this is an orphaned volume from our driver
		klog.Infof("Found orphaned volume directory (PV deleted): %s", volumeDir)
		ns.reclaimOrphanedVolume(volumeID, volumeDir)
	}

	klog.Infof("Orphaned volume cleanup completed")
}

// reclaimOrphanedVolume tears down every layer a deleted PV left behind.
func (ns *NodeServer) reclaimOrphanedVolume(volumeID, volumeDir string) {
	defer ns.s3SyncMgr.lockVolume(volumeID)()

	// Empty staging path: the PV is gone, so unuploaded writes have nowhere left
	// to go and must not block the reclaim.
	if err := ns.cleanupS3Sync(volumeID, ""); err != nil {
		klog.Warningf("Failed to cleanup S3 sync for orphaned volume %s: %v", volumeID, err)
	}

	// A force-killed pod leaves bind, staging mount, mapper, loop device and
	// backing file behind; the mapper cannot close while anything is mounted on
	// it, and the backing file stays allocated until reboot.
	ns.releaseVolumeMounts(volumeID)

	// Clean up LUKS device (pass empty staging path for orphan cleanup)
	if err := ns.cleanupVolumeStaging(volumeID, ""); err != nil {
		klog.Warningf("Failed to cleanup LUKS for orphaned volume %s: %v, skipping removal", volumeID, err)
		return
	}

	// Remove the orphaned directory
	if err := os.RemoveAll(volumeDir); err != nil {
		klog.Warningf("Failed to remove orphaned volume directory %s: %v", volumeDir, err)
		return
	}
	klog.Infof("Successfully removed orphaned volume directory: %s", volumeDir)
}

// releaseVolumeMounts lazily unmounts everything served by a volume's mapper,
// deepest bind first, so the mapper can close and free its loop device. Lazy
// because a consumer that died mid-write still holds references.
func (ns *NodeServer) releaseVolumeMounts(volumeID string) {
	device := ns.luksManager.GetMappedDevicePath(ns.luksManager.GenerateMapperName(volumeID))
	for _, target := range mountsBackedBy(device) {
		klog.Infof("Volume %s: releasing leaked mount %s (backed by %s)", volumeID, target, device)
		if err := runCmdBounded(30*time.Second, "nsenter", "-t", "1", "-m", "umount", "-l", target); err != nil {
			klog.Warningf("Volume %s: umount -l %s failed: %v", volumeID, target, err)
		}
	}
}

// initializeKubernetesClient sets up the Kubernetes client with proper error handling
func initializeKubernetesClient() kubernetes.Interface {
	config, err := rest.InClusterConfig()
	if err != nil {
		klog.Errorf("Failed to create in-cluster config: %v", err)
		return nil
	}

	// Configure client timeouts for better network handling
	config.Timeout = 10 * 1000000000 // 10 seconds in nanoseconds
	config.QPS = 20
	config.Burst = 30

	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		klog.Errorf("Failed to create kubernetes clientset: %v", err)
		return nil
	}

	klog.Infof("Successfully initialized Kubernetes client with API server: %s", config.Host)
	return clientset
}

// =============================================================================
// CSI Node Service Implementation
// =============================================================================

// NodeStageVolume stages a volume on the node
func (ns *NodeServer) NodeStageVolume(ctx context.Context, req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	klog.Infof("NodeStageVolume called for volume %s", req.GetVolumeId())

	// Validate request parameters
	if err := ns.validateStageVolumeRequest(req); err != nil {
		return nil, err
	}

	volumeID := req.GetVolumeId()
	stagingTargetPath := req.GetStagingTargetPath()

	// Idempotency. Must branch on the backend: isVolumeStaged answers for LUKS
	// only, and its first test is IsLUKSOpened — which an S3 volume never
	// satisfies, so an S3 re-stage would always fall through and tear down a
	// healthy mount to rebuild it.
	staged, err := ns.isAlreadyStaged(volumeID, stagingTargetPath, req.GetVolumeContext())
	if err != nil {
		return nil, status.Errorf(codes.Aborted, "Volume %s: %v", volumeID, err)
	}
	if staged {
		klog.Infof("Volume %s is already staged at %s, returning success", volumeID, stagingTargetPath)
		return &csi.NodeStageVolumeResponse{}, nil
	}

	// Prepare volume staging
	stageParams, err := ns.prepareVolumeStaging(req)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Failed to prepare volume staging: %v", err)
	}

	// Choose storage backend
	if ns.isS3Backend(req.GetVolumeContext()) {
		// S3 backend - no LUKS, files encrypted individually
		defer ns.s3SyncMgr.lockVolume(volumeID)()
		ns.s3SyncMgr.markVolumeSetupInProgress(req.GetVolumeId())
		defer ns.s3SyncMgr.markVolumeSetupComplete(req.GetVolumeId())

		if err := ns.setupS3Volume(stageParams, req.GetVolumeContext(), req.GetSecrets()); err != nil {
			return nil, status.Errorf(codes.Internal, "Failed to setup S3 volume: %v", err)
		}
	} else {
		// Local LUKS backend - traditional approach
		if err := ns.setupLUKSDevice(stageParams); err != nil {
			return nil, status.Errorf(codes.Internal, "Failed to setup LUKS device: %v", err)
		}

		// Mount and configure the LUKS volume
		if err := ns.mountAndConfigureVolume(stageParams); err != nil {
			// Close the mapper opened above so a mount failure doesn't leak it.
			if cerr := ns.luksManager.CloseLUKS(stageParams.mapperName); cerr != nil {
				klog.Warningf("Volume %s: failed to close LUKS after mount failure: %v", volumeID, cerr)
			}
			return nil, status.Errorf(codes.Internal, "Failed to mount and configure volume: %v", err)
		}
	}

	klog.Infof("Successfully staged volume %s", volumeID)
	return &csi.NodeStageVolumeResponse{}, nil
}

// NodeUnstageVolume unstages a volume from the node
func (ns *NodeServer) NodeUnstageVolume(ctx context.Context, req *csi.NodeUnstageVolumeRequest) (*csi.NodeUnstageVolumeResponse, error) {
	klog.Infof("NodeUnstageVolume called with request: %+v", req)

	// Validate request parameters
	if err := ns.validateUnstageVolumeRequest(req); err != nil {
		return nil, err
	}

	volumeID := req.GetVolumeId()
	stagingTargetPath := req.GetStagingTargetPath()

	// Serialize against staging and reconcile.
	defer ns.s3SyncMgr.lockVolume(volumeID)()

	if err := ns.cleanupS3Sync(volumeID, stagingTargetPath); err != nil {
		if errors.Is(err, ErrUnuploadedData) {
			// Success here is the CO's signal that the volume is detached and may
			// be published on another node. While this node holds the only copy of
			// any data, that signal would be a lie the consumer sees as an empty
			// volume — so fail, and let kubelet retry until the upload finishes.
			klog.Errorf("Volume %s: refusing to unstage, %v", volumeID, err)
			return nil, status.Errorf(codes.FailedPrecondition,
				"Refusing to unstage volume %s: %v", volumeID, err)
		}
		klog.Errorf("Failed to cleanup S3 sync for volume %s: %v", volumeID, err)
	}

	if err := ns.cleanupVolumeStaging(volumeID, stagingTargetPath); err != nil {
		return nil, status.Errorf(codes.Internal, "Failed to cleanup volume staging: %v", err)
	}

	klog.Infof("Successfully unstaged volume %s", volumeID)
	return &csi.NodeUnstageVolumeResponse{}, nil
}

// NodePublishVolume publishes a volume to make it available to workloads
func (ns *NodeServer) NodePublishVolume(ctx context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	klog.Infof("NodePublishVolume called for volume %s", req.GetVolumeId())

	// Validate request parameters
	if err := ns.validatePublishVolumeRequest(req); err != nil {
		return nil, err
	}

	volumeID := req.GetVolumeId()
	stagingTargetPath := req.GetStagingTargetPath()
	targetPath := req.GetTargetPath()
	fsGroup := ns.extractFsGroup(req.GetVolumeContext(), req.GetVolumeCapability())

	// For S3 volumes, mark setup-in-progress for the entire publish flow
	// (staging restore + bind mount) to prevent the stale mount detector
	// from interfering between mount completion and bind mount.
	isS3 := ns.isS3Backend(req.GetVolumeContext())
	if isS3 {
		// Two pods publishing the same volume race into the restore path below.
		defer ns.s3SyncMgr.lockVolume(volumeID)()
		ns.s3SyncMgr.markVolumeSetupInProgress(volumeID)
		defer ns.s3SyncMgr.markVolumeSetupComplete(volumeID)
	}

	// Ensure volume is staged, restore if needed after reboot
	if err := ns.ensureVolumeStaged(ctx, req); err != nil {
		return nil, status.Errorf(codes.Internal, "Failed to ensure volume staged: %v", err)
	}

	// Binding a staging path with no live FUSE mount captures the empty directory
	// underneath, and the pod then writes plaintext to the node's disk. A Pending
	// pod is recoverable; that bind is not.
	if isS3 {
		if err := ns.verifyS3StagingLive(stagingTargetPath); err != nil {
			return nil, status.Errorf(codes.FailedPrecondition,
				"Refusing to publish volume %s: %v", volumeID, err)
		}
	}

	// Apply fsGroup permissions if available from pod lookup but not applied during staging.
	// With fsGroupPolicy=None, NodeStageVolume does not receive pod info, so fsGroup from
	// the pod's securityContext is only available here (via podInfoOnMount). For LUKS volumes
	// we apply chown/chmod on the staging path; for S3 volumes FUSE UID/GID was already set
	// at mount time (if StorageClass had fsGroup), so we only need this for LUKS.
	if fsGroup != nil && !isS3 {
		if err := ns.applyFsGroupPermissions(stagingTargetPath, *fsGroup, extractFsMode(req.GetVolumeContext())); err != nil {
			klog.Warningf("Failed to apply fsGroup %d during publish for volume %s: %v", *fsGroup, volumeID, err)
		}
	}

	// Create bind mount
	if err := ns.bindMount(stagingTargetPath, targetPath, req.GetReadonly(), fsGroup); err != nil {
		return nil, status.Errorf(codes.Internal, "Failed to bind mount: %v", err)
	}

	klog.Infof("Successfully published volume %s", volumeID)
	return &csi.NodePublishVolumeResponse{}, nil
}

// NodeUnpublishVolume unpublishes a volume
func (ns *NodeServer) NodeUnpublishVolume(ctx context.Context, req *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	klog.Infof("NodeUnpublishVolume called with request: %+v", req)

	if req.GetTargetPath() == "" {
		return nil, status.Error(codes.InvalidArgument, "Target path missing in request")
	}

	// Unmount target path
	if err := ns.unmountPath(req.GetTargetPath()); err != nil {
		return nil, status.Errorf(codes.Internal, "Failed to unmount target path: %v", err)
	}

	klog.Infof("Successfully unpublished volume at %s", req.GetTargetPath())
	return &csi.NodeUnpublishVolumeResponse{}, nil
}

// NodeExpandVolume expands a volume
func (ns *NodeServer) NodeExpandVolume(ctx context.Context, req *csi.NodeExpandVolumeRequest) (*csi.NodeExpandVolumeResponse, error) {
	klog.Infof("NodeExpandVolume called with request: %+v", stripSecrets(req))

	// Validate request parameters
	expandParams, err := ns.validateAndPrepareExpansionRequest(ctx, req)
	if err != nil {
		return nil, err
	}

	// Always run the full expansion chain: every step is idempotent, and the backing
	// file alone being at size does not mean the loop/LUKS/filesystem layers followed.
	if err := ns.performVolumeExpansion(ctx, expandParams); err != nil {
		return nil, err
	}

	klog.Infof("Successfully expanded volume %s to %d bytes", expandParams.volumeID, expandParams.requestedBytes)
	return &csi.NodeExpandVolumeResponse{CapacityBytes: expandParams.requestedBytes}, nil
}

// NodeGetCapabilities returns the capabilities of the node service
func (ns *NodeServer) NodeGetCapabilities(ctx context.Context, req *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	return &csi.NodeGetCapabilitiesResponse{
		Capabilities: []*csi.NodeServiceCapability{
			{
				Type: &csi.NodeServiceCapability_Rpc{
					Rpc: &csi.NodeServiceCapability_RPC{
						Type: csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME,
					},
				},
			},
			{
				Type: &csi.NodeServiceCapability_Rpc{
					Rpc: &csi.NodeServiceCapability_RPC{
						Type: csi.NodeServiceCapability_RPC_EXPAND_VOLUME,
					},
				},
			},
		},
	}, nil
}

// NodeGetInfo returns information about the node
func (ns *NodeServer) NodeGetInfo(ctx context.Context, req *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	ns.lastNodeGetInfo.Store(time.Now().UnixNano())
	return &csi.NodeGetInfoResponse{
		NodeId: ns.driver.nodeID,
		AccessibleTopology: &csi.Topology{
			Segments: map[string]string{TopologyKeyNode: ns.driver.nodeID},
		},
	}, nil
}

// NodeGetVolumeStats returns volume statistics
func (ns *NodeServer) NodeGetVolumeStats(ctx context.Context, req *csi.NodeGetVolumeStatsRequest) (*csi.NodeGetVolumeStatsResponse, error) {
	return nil, status.Error(codes.Unimplemented, "NodeGetVolumeStats is not implemented")
}

// =============================================================================
// Request Validation Methods
// =============================================================================

// validateStageVolumeRequest validates the NodeStageVolume request
func (ns *NodeServer) validateStageVolumeRequest(req *csi.NodeStageVolumeRequest) error {
	if req.GetVolumeId() == "" {
		return status.Error(codes.InvalidArgument, "Volume ID missing in request")
	}
	if req.GetStagingTargetPath() == "" {
		return status.Error(codes.InvalidArgument, "Staging target path missing in request")
	}
	if req.GetVolumeCapability() == nil {
		return status.Error(codes.InvalidArgument, "Volume capability missing in request")
	}
	return nil
}

// validateUnstageVolumeRequest validates the NodeUnstageVolume request
func (ns *NodeServer) validateUnstageVolumeRequest(req *csi.NodeUnstageVolumeRequest) error {
	if req.GetVolumeId() == "" {
		return status.Error(codes.InvalidArgument, "Volume ID missing in request")
	}
	if req.GetStagingTargetPath() == "" {
		return status.Error(codes.InvalidArgument, "Staging target path missing in request")
	}
	return nil
}

// validatePublishVolumeRequest validates the NodePublishVolume request
func (ns *NodeServer) validatePublishVolumeRequest(req *csi.NodePublishVolumeRequest) error {
	if req.GetVolumeId() == "" {
		return status.Error(codes.InvalidArgument, "Volume ID missing in request")
	}
	if req.GetStagingTargetPath() == "" {
		return status.Error(codes.InvalidArgument, "Staging target path missing in request")
	}
	if req.GetTargetPath() == "" {
		return status.Error(codes.InvalidArgument, "Target path missing in request")
	}
	return nil
}

// =============================================================================
// Volume Staging Preparation
// =============================================================================

// StagingParameters holds parameters for volume staging operations
type StagingParameters struct {
	volumeID          string
	stagingTargetPath string
	localPath         string
	backingFile       string
	passphrase        string
	mapperName        string
	mappedDevice      string
	fsGroup           *int64
	fsMode            string
	volumeCapability  *csi.VolumeCapability
}

// prepareVolumeStaging prepares parameters for volume staging
// For S3 volumes, backing file and LUKS-related fields are not populated
func (ns *NodeServer) prepareVolumeStaging(req *csi.NodeStageVolumeRequest) (*StagingParameters, error) {
	volumeID := req.GetVolumeId()
	fsGroup := ns.extractFsGroup(req.GetVolumeContext(), req.GetVolumeCapability())

	params := &StagingParameters{
		volumeID:          volumeID,
		stagingTargetPath: req.GetStagingTargetPath(),
		fsGroup:           fsGroup,
		fsMode:            extractFsMode(req.GetVolumeContext()),
		volumeCapability:  req.GetVolumeCapability(),
	}

	// S3 volumes don't use local LUKS backing files
	if ns.isS3Backend(req.GetVolumeContext()) {
		return params, nil
	}

	// LUKS volumes: setup local path and backing file
	localPath := GetLocalPath(volumeID)
	backingFile := GenerateBackingFilePath(localPath, volumeID)

	// Ensure local path directory exists
	if err := os.MkdirAll(localPath, 0755); err != nil {
		return nil, fmt.Errorf("failed to create local path directory %s: %v", localPath, err)
	}

	// Create backing file if it doesn't exist
	if err := ns.ensureBackingFileExists(req, backingFile); err != nil {
		return nil, fmt.Errorf("failed to ensure backing file: %v", err)
	}

	// Get passphrase
	passphrase, err := ns.getPassphraseFromRequest(req)
	if err != nil {
		return nil, fmt.Errorf("failed to get passphrase: %v", err)
	}

	mapperName := ns.luksManager.GenerateMapperName(volumeID)
	mappedDevice := ns.luksManager.GetMappedDevicePath(mapperName)

	params.localPath = localPath
	params.backingFile = backingFile
	params.passphrase = passphrase
	params.mapperName = mapperName
	params.mappedDevice = mappedDevice

	return params, nil
}

// isAlreadyStaged reports whether a re-stage can return success untouched.
// A kubelet restart re-issues NodeStageVolume for every volume it holds, so a
// wrong "no" here is not cosmetic: it unmounts a live FUSE mount, strands the
// old VFS instance with no live mount to shut it down through (leaking it and
// its cache generation for the life of the process), and arms rclone's
// unmount-by-path finalizer to rip out the successor mount.
// A non-nil error means staged-ness could not be established; the caller must
// fail the RPC rather than stage, and let kubelet retry.
func (ns *NodeServer) isAlreadyStaged(volumeID, stagingTargetPath string, volumeContext map[string]string) (bool, error) {
	if !ns.isS3Backend(volumeContext) {
		return ns.isVolumeStaged(volumeID, stagingTargetPath), nil
	}
	// Mounted is not enough: a dead FUSE is still a mount point. Require the
	// same live, serving mount the publish path demands.
	err := ns.verifyS3StagingLive(stagingTargetPath)
	if err == nil {
		return true, nil
	}
	if !rclone.HostMountsKnown() {
		// Live and unverifiable look identical here, and only one of them is
		// safe to act on: staging over a mount we cannot see would tear it out.
		return false, fmt.Errorf("cannot verify the staging mount at %s: %v", stagingTargetPath, err)
	}
	klog.Infof("S3 volume %s is not live at %s (%v), staging it", volumeID, stagingTargetPath, err)
	return false, nil
}

// ensureVolumeStaged ensures the volume is staged, restoring if needed after reboot
func (ns *NodeServer) ensureVolumeStaged(ctx context.Context, req *csi.NodePublishVolumeRequest) error {
	volumeID := req.GetVolumeId()
	stagingTargetPath := req.GetStagingTargetPath()
	volumeContext := req.GetVolumeContext()

	// Check if volume is already staged
	if ns.isS3Backend(volumeContext) {
		// A dead FUSE is still a mount point; require a live, serving one.
		err := ns.verifyS3StagingLive(stagingTargetPath)
		if err == nil {
			return nil
		}
		if !rclone.HostMountsKnown() {
			// Absent and unverifiable look identical; re-mounting blind risks a
			// double mount.
			return fmt.Errorf("cannot verify the staging mount at %s: %v", stagingTargetPath, err)
		}
		klog.Infof("S3 volume %s not usable at %s (%v), attempting to restore", volumeID, stagingTargetPath, err)
		return ns.restoreS3VolumeStaging(volumeID, stagingTargetPath, volumeContext, req.GetSecrets(), req.GetVolumeCapability())
	}

	// LUKS volumes: use existing check
	if !ns.isVolumeStaged(volumeID, stagingTargetPath) {
		klog.Infof("LUKS volume %s not staged at %s, attempting to restore", volumeID, stagingTargetPath)
		return ns.restoreLUKSVolumeStaging(ctx, volumeID, stagingTargetPath, volumeContext)
	}

	return nil
}

// =============================================================================
// System Operations
// =============================================================================

// isMountPoint checks if the given path is a mount point in the HOST mount
// namespace — never stats the path, so a wedged FUSE mount (stuck serve loop,
// open fd) cannot hang CSI handlers in uninterruptible sleep, and never trusts
// our own namespace, which can retain mounts the host has already dropped.
func (ns *NodeServer) isMountPoint(path string) bool {
	return rclone.IsHostMountPoint(path)
}

// isMountedFrom checks if the given path is mounted from the specified device
func (ns *NodeServer) isMountedFrom(path, device string) bool {
	cmd := exec.Command("findmnt", "-n", "-o", "SOURCE", path)
	output, err := cmd.Output()
	if err != nil {
		return false
	}

	mountedFrom := strings.TrimSpace(string(output))
	return mountedFrom == device
}

// unmountPath unmounts a path, idempotently. It never stats it: on a wedged
// FUSE bind stat() parks the caller in uninterruptible sleep, and this runs
// inside NodeUnpublishVolume — kubelet's teardown would wedge with us.
func (ns *NodeServer) unmountPath(targetPath string) error {
	depth, known := rclone.HostMountDepth(targetPath)
	if !known {
		// Unknown: attempt the unmount anyway. A no-op umount is harmless;
		// skipping a needed one leaves the mount pinned forever.
		klog.Warningf("Host mount table unreadable; attempting unmount of %s regardless", targetPath)
		if err := unmountHostOnce(targetPath, true); err != nil {
			// Indistinguishable from "already gone". Failing here would wedge
			// NodeUnpublishVolume forever; if it really is mounted, kubelet's
			// own rmdir fails and it retries us.
			klog.Warningf("Could not unmount %s and the mount table is unreadable; reporting success so pod "+
				"teardown is not wedged (kubelet retries if the mount is in fact still there): %v", targetPath, err)
		}
		return nil
	}
	if depth == 0 {
		klog.Infof("Target path %s is not a mount point, nothing to unmount", targetPath)
		return nil
	}

	// Every layer, in the host namespace where the bind was made: one left
	// buried keeps the volume pinned where nothing later can see it.
	if err := unmountHostStack(targetPath); err != nil {
		return fmt.Errorf("failed to unmount %s: %w", targetPath, err)
	}
	return nil
}

// bindMount creates a simple bind mount from source to target
func (ns *NodeServer) bindMount(sourcePath, targetPath string, readonly bool, fsGroup *int64) error {
	// Create target directory in host namespace using nsenter. Bounded: mkdir
	// and mount both take the kernel mount lock, which a wedged umount
	// elsewhere on the node can hold indefinitely.
	mkdirArgs := []string{"-t", "1", "-m", "-u", "mkdir", "-p", targetPath}
	klog.Infof("Creating target directory with nsenter: nsenter %v", mkdirArgs)
	if err := runCmdBounded(60*time.Second, "nsenter", mkdirArgs...); err != nil {
		return fmt.Errorf("failed to create target directory in host namespace: %v", err)
	}

	// Create bind mount using nsenter to operate in host namespace
	args := []string{"-t", "1", "-m", "-u", "mount", "--bind", sourcePath, targetPath}

	klog.Infof("Executing nsenter bind mount: nsenter %v", args)
	if err := runCmdBounded(60*time.Second, "nsenter", args...); err != nil {
		return fmt.Errorf("failed to nsenter bind mount %s to %s: %v", sourcePath, targetPath, err)
	}

	// Set readonly if requested
	if readonly {
		if err := runCmdBounded(60*time.Second, "mount", "-o", "remount,ro", targetPath); err != nil {
			return fmt.Errorf("failed to remount as readonly: %v", err)
		}
	}

	return nil
}

// =============================================================================
// Permission and Security Management
// =============================================================================

// extractFsGroup extracts the fsGroup from volume context or volume capability.
// Priority: 1) manual StorageClass parameter, 2) VolumeMountGroup from CSI request,
// 3) pod's securityContext.fsGroup via Kubernetes API lookup, 4) nil.
//
// fsGroupPolicy is set to None so kubelet does not recursively chown the mount
// (which causes "software caused connection abort" on S3 FUSE mounts with many
// files). The driver applies fsGroup itself: via FUSE UID/GID for S3 volumes,
// and via applyFsGroupPermissions for LUKS volumes. With fsGroupPolicy=None,
// kubelet does not send VolumeMountGroup, so we fall back to looking up the
// pod's securityContext.fsGroup via the Kubernetes API (podInfoOnMount provides
// pod name and namespace in the volume context).
func (ns *NodeServer) extractFsGroup(volumeContext map[string]string, volumeCapability *csi.VolumeCapability) *int64 {
	// Check for manual fsGroup override in StorageClass parameters
	if fsGroupStr, exists := volumeContext["fsGroup"]; exists {
		if fsGroup, err := strconv.ParseInt(fsGroupStr, 10, 64); err == nil {
			klog.Infof("Using manual fsGroup %d from StorageClass parameters", fsGroup)
			return &fsGroup
		}
	}

	// Fall back to VolumeMountGroup from CSI request (only populated with fsGroupPolicy: File)
	if volumeCapability != nil {
		if mount := volumeCapability.GetMount(); mount != nil {
			if mountGroup := mount.GetVolumeMountGroup(); mountGroup != "" {
				if fsGroup, err := strconv.ParseInt(mountGroup, 10, 64); err == nil {
					klog.Infof("Using fsGroup %d from VolumeMountGroup", fsGroup)
					return &fsGroup
				}
			}
		}
	}

	// Fall back to pod's securityContext.fsGroup via Kubernetes API lookup.
	// With fsGroupPolicy=None, kubelet does not send VolumeMountGroup, so we
	// look up the pod directly using info from podInfoOnMount.
	if fsGroup := ns.extractFsGroupFromPod(volumeContext); fsGroup != nil {
		return fsGroup
	}

	klog.Infof("No fsGroup found - using default permissions")
	return nil
}

// extractFsGroupFromPod looks up the pod's securityContext.fsGroup using the
// pod name and namespace provided by podInfoOnMount in the volume context.
func (ns *NodeServer) extractFsGroupFromPod(volumeContext map[string]string) *int64 {
	if ns.clientset == nil {
		return nil
	}

	podName := volumeContext["csi.storage.k8s.io/pod.name"]
	podNamespace := volumeContext["csi.storage.k8s.io/pod.namespace"]
	if podName == "" || podNamespace == "" {
		return nil
	}

	pod, err := ns.clientset.CoreV1().Pods(podNamespace).Get(context.Background(), podName, metav1.GetOptions{})
	if err != nil {
		klog.Warningf("Failed to get pod %s/%s for fsGroup lookup: %v", podNamespace, podName, err)
		return nil
	}

	if pod.Spec.SecurityContext != nil && pod.Spec.SecurityContext.FSGroup != nil {
		fsGroup := *pod.Spec.SecurityContext.FSGroup
		klog.Infof("Using fsGroup %d from pod %s/%s securityContext", fsGroup, podNamespace, podName)
		return &fsGroup
	}

	return nil
}

// FsModeParam is the StorageClass parameter overriding the recursive mode the
// driver applies when an fsGroup is set. Defaults to defaultFsMode.
const FsModeParam = "fs-mode"

// defaultFsMode is 0750: the driver chowns owner to the fsGroup, so that
// process gets full access. Workloads needing group-write can set fs-mode.
const defaultFsMode = "0750"

// extractFsMode returns the recursive permission mode from the StorageClass
// parameters, or defaultFsMode if unset/invalid.
func extractFsMode(volumeContext map[string]string) string {
	mode := volumeContext[FsModeParam]
	if mode == "" {
		return defaultFsMode
	}
	if !isValidOctalMode(mode) {
		klog.Warningf("Invalid fs-mode %q, using default %s", mode, defaultFsMode)
		return defaultFsMode
	}
	return mode
}

// isValidOctalMode reports whether s is a 3- or 4-digit octal permission string.
func isValidOctalMode(s string) bool {
	if len(s) < 3 || len(s) > 4 {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '7' {
			return false
		}
	}
	return true
}

// applyFsGroupPermissions applies fsGroup ownership and the configured mode to
// the bind mount target. mode defaults to defaultFsMode when empty.
func (ns *NodeServer) applyFsGroupPermissions(targetPath string, fsGroup int64, mode string) error {
	if mode == "" {
		mode = defaultFsMode
	}
	klog.Infof("Applying fsGroup %d (mode %s) recursively to %s", fsGroup, mode, targetPath)

	// Recursive chown using nsenter to operate in host namespace
	chownCmd := exec.Command("nsenter", "-t", "1", "-m", "-u", "chown", "-R", fmt.Sprintf("%d:%d", fsGroup, fsGroup), targetPath)
	if output, err := chownCmd.CombinedOutput(); err != nil {
		klog.Errorf("nsenter chown command failed: %v, output: %s", err, string(output))
		return fmt.Errorf("failed to recursively apply fsGroup with nsenter: %v, output: %s", err, string(output))
	} else {
		klog.Infof("nsenter chown command successful, output: %s", string(output))
	}

	// Apply the directory mode using nsenter
	chmodCmd := exec.Command("nsenter", "-t", "1", "-m", "-u", "chmod", "-R", mode, targetPath)
	if output, err := chmodCmd.CombinedOutput(); err != nil {
		klog.Errorf("nsenter chmod command failed: %v, output: %s", err, string(output))
		return fmt.Errorf("failed to recursively chmod with nsenter: %v, output: %s", err, string(output))
	} else {
		klog.Infof("nsenter chmod command successful, output: %s", string(output))
	}

	klog.Infof("Successfully applied fsGroup %d permissions recursively to %s", fsGroup, targetPath)
	return nil
}
