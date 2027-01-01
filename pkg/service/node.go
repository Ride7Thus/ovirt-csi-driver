package service

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/container-storage-interface/spec/lib/go/csi"
	volumemanager "github.com/ovirt/csi-driver/pkg/utils"
	ovirtclient "github.com/ovirt/go-ovirt-client/v2"
	"golang.org/x/net/context"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog"
	"k8s.io/utils/mount"
)

// DefaultMaxVolumesPerNode is above the default limit of 110 pods per node, so it
// only stops the scheduler from piling up volumes on one VM. The engine itself
// allows up to 16383 virtio_scsi disks.
const DefaultMaxVolumesPerNode = 128

// NodeService implements the node interface. It never talks to the oVirt engine:
// everything it needs to know comes in the requests and from the devices.
type NodeService struct {
	nodeId ovirtclient.VMID
	// MaxVolumesPerNode is reported to the scheduler. 0 means there is no limit.
	MaxVolumesPerNode int64
	// Mounter and Devices can be replaced before the driver starts, for tests.
	Mounter mount.Interface
	Devices DeviceManager

	// stageLock serializes checking and mounting of staging paths.
	stageLock sync.Mutex
}

var NodeCaps = []csi.NodeServiceCapability_RPC_Type{
	csi.NodeServiceCapability_RPC_STAGE_UNSTAGE_VOLUME,
	csi.NodeServiceCapability_RPC_GET_VOLUME_STATS,
	csi.NodeServiceCapability_RPC_EXPAND_VOLUME,
}

// findDevice returns the device of the volume that the request refers to.
func (n *NodeService) findDevice(volumeID string, publishContext map[string]string) (string, error) {
	diskID := publishContext[PublishContextDiskID]
	if diskID == "" {
		// The volume was attached by a driver version that returned no publish context
		diskID = volumeID
	}
	device, err := n.Devices.FindDevice(diskID, publishContext[PublishContextDiskInterface])
	if err != nil {
		klog.Errorf("Failed to find the device of volume %s on node %s: %v", volumeID, n.nodeId, err)
		return "", err
	}
	return device, nil
}

func (n *NodeService) NodeStageVolume(_ context.Context, req *csi.NodeStageVolumeRequest) (*csi.NodeStageVolumeResponse, error) {
	volumeID := req.GetVolumeId()
	if volumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "NodeStageVolumeRequest didn't contain required field VolumeId")
	}
	stagingPath := req.GetStagingTargetPath()
	if stagingPath == "" {
		return nil, status.Error(codes.InvalidArgument, "NodeStageVolumeRequest didn't contain required field StagingTargetPath")
	}
	if req.GetVolumeCapability() == nil {
		return nil, status.Error(codes.InvalidArgument, "NodeStageVolumeRequest didn't contain required field VolumeCapability")
	}

	klog.Infof("Staging volume %s at %s", volumeID, stagingPath)

	if req.GetVolumeCapability().GetBlock() != nil {
		klog.Infof("Volume %s is a block volume, no need for staging", volumeID)
		return &csi.NodeStageVolumeResponse{}, nil
	}

	device, err := n.findDevice(volumeID, req.GetPublishContext())
	if err != nil {
		return nil, err
	}
	staged, err := n.isStaged(device, stagingPath)
	if err != nil {
		return nil, err
	}
	if staged {
		klog.Infof("Volume %s is already staged", volumeID)
		return &csi.NodeStageVolumeResponse{}, nil
	}

	// is there a filesystem on this device?
	filesystem, err := n.Devices.GetFilesystem(device)
	if err != nil {
		klog.Errorf("Failed to fetch device info for volume %s on node %s", volumeID, n.nodeId)
		return nil, err
	}
	mountCapability := req.GetVolumeCapability().GetMount()
	if filesystem != "" {
		klog.Infof("Detected fs %s", filesystem)
	} else {
		// no filesystem - create it
		fsType := mountCapability.GetFsType()
		klog.Infof("Creating FS %s on device %s", fsType, device)
		if err := n.Devices.MakeFilesystem(device, fsType); err != nil {
			klog.Errorf("Could not create filesystem %s on %s", fsType, device)
			return nil, err
		}
	}

	if err := n.mountStaging(device, stagingPath, mountCapability); err != nil {
		return nil, err
	}
	return &csi.NodeStageVolumeResponse{}, nil
}

// mountStaging mounts the device at the staging path unless it is mounted already.
func (n *NodeService) mountStaging(device string, stagingPath string, capability *csi.VolumeCapability_MountVolume) error {
	n.stageLock.Lock()
	defer n.stageLock.Unlock()

	mounted, err := n.isMounted(stagingPath)
	if err != nil || mounted {
		return err
	}
	if err := os.MkdirAll(stagingPath, 0750); err != nil {
		return status.Errorf(codes.Internal, "failed to create staging path %s: %v", stagingPath, err)
	}
	klog.Infof("Mounting device %s at staging path %s with FS type %s, options %v",
		device, stagingPath, capability.GetFsType(), capability.GetMountFlags())
	if err := n.Mounter.Mount(device, stagingPath, capability.GetFsType(), capability.GetMountFlags()); err != nil {
		return status.Errorf(codes.Internal, "failed to mount %s at %s: %v", device, stagingPath, err)
	}
	return nil
}

// isStaged tells whether the device is mounted at the staging path. A disk that was detached while
// it was mounted leaves a dead mount behind, and gets a new device when it is attached again. Such a
// mount only returns I/O errors, so it is removed.
func (n *NodeService) isStaged(device string, stagingPath string) (bool, error) {
	n.stageLock.Lock()
	defer n.stageLock.Unlock()

	mounted, err := n.isMounted(stagingPath)
	if err != nil || !mounted {
		return false, err
	}
	mountedDevice, err := n.mountedDevice(stagingPath)
	if err != nil {
		return false, status.Errorf(codes.Internal, "failed to find what is mounted at %s: %v", stagingPath, err)
	}
	wanted := resolveDevice(device)
	if mountedDevice == wanted {
		return true, nil
	}
	klog.Warningf("%s is mounted at staging path %s instead of %s, unmounting it", mountedDevice, stagingPath, wanted)
	if err := n.Mounter.Unmount(stagingPath); err != nil {
		return false, status.Errorf(codes.Internal, "failed to unmount %s: %v", stagingPath, err)
	}
	return false, nil
}

// mountedDevice returns the device of the topmost mount at the path.
func (n *NodeService) mountedDevice(path string) (string, error) {
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	mounts, err := n.Mounter.List()
	if err != nil {
		return "", err
	}
	for i := len(mounts) - 1; i >= 0; i-- {
		if mounts[i].Path != path {
			continue
		}
		return resolveDevice(mounts[i].Device), nil
	}
	return "", fmt.Errorf("%s is not in the list of mounts", path)
}

// resolveDevice follows the links to a device. The one of a dead mount doesn't exist any more, so
// its path is left as it is.
func resolveDevice(device string) string {
	if resolved, err := filepath.EvalSymlinks(device); err == nil {
		return resolved
	}
	return device
}

func (n *NodeService) isMounted(path string) (bool, error) {
	notMounted, err := n.Mounter.IsLikelyNotMountPoint(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, status.Errorf(codes.Internal, "failed to check if %s is mounted: %v", path, err)
	}
	return !notMounted, nil
}

func (n *NodeService) NodeUnstageVolume(_ context.Context, req *csi.NodeUnstageVolumeRequest) (*csi.NodeUnstageVolumeResponse, error) {
	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "NodeUnstageVolumeRequest didn't contain required field VolumeId")
	}
	stagingPath := req.GetStagingTargetPath()
	if stagingPath == "" {
		return nil, status.Error(codes.InvalidArgument, "NodeUnstageVolumeRequest didn't contain required field StagingTargetPath")
	}

	n.stageLock.Lock()
	defer n.stageLock.Unlock()
	// Block volumes and volumes staged by older driver versions are not mounted there
	mounted, err := n.isMounted(stagingPath)
	if err != nil {
		return nil, err
	}
	if mounted {
		klog.Infof("Unmounting staging path %s", stagingPath)
		if err := n.Mounter.Unmount(stagingPath); err != nil {
			return nil, status.Errorf(codes.Internal, "failed to unmount %s: %v", stagingPath, err)
		}
	}
	return &csi.NodeUnstageVolumeResponse{}, nil
}

func (n *NodeService) NodePublishVolume(_ context.Context, req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	volumeID := req.GetVolumeId()
	if volumeID == "" {
		return nil, status.Error(codes.InvalidArgument, "NodePublishVolumeRequest didn't contain required field VolumeId")
	}
	targetPath := req.GetTargetPath()
	if targetPath == "" {
		return nil, status.Error(codes.InvalidArgument, "NodePublishVolumeRequest didn't contain required field TargetPath")
	}
	if req.GetVolumeCapability() == nil {
		return nil, status.Error(codes.InvalidArgument, "NodePublishVolumeRequest didn't contain required field VolumeCapability")
	}

	mounted, err := n.isMounted(targetPath)
	if err != nil {
		return nil, err
	}
	if mounted {
		klog.Infof("Volume %s is already published at %s", volumeID, targetPath)
		return &csi.NodePublishVolumeResponse{}, nil
	}

	if req.GetVolumeCapability().GetBlock() != nil {
		return n.publishBlockVolume(req)
	}
	return n.publishMountVolume(req)
}

// bindOptions returns the options for mounting the volume at the target path. The read-only
// flag belongs to this mount only, other pods on the node may use the volume for writing.
func bindOptions(req *csi.NodePublishVolumeRequest) []string {
	options := []string{"bind"}
	if req.GetReadonly() ||
		req.GetVolumeCapability().GetAccessMode().GetMode() == csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY {
		options = append(options, "ro")
	}
	return options
}

func (n *NodeService) publishMountVolume(req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	stagingPath, targetPath := req.GetStagingTargetPath(), req.GetTargetPath()
	if stagingPath == "" {
		return nil, status.Error(codes.InvalidArgument, "NodePublishVolumeRequest didn't contain required field StagingTargetPath")
	}
	mountCapability := req.GetVolumeCapability().GetMount()

	staged, err := n.isMounted(stagingPath)
	if err != nil {
		return nil, err
	}
	if !staged {
		// Older driver versions didn't mount anything when staging. If the driver was
		// upgraded while the volume was staged, the staging has to be completed here.
		device, err := n.findDevice(req.GetVolumeId(), req.GetPublishContext())
		if err != nil {
			return nil, err
		}
		if err := n.mountStaging(device, stagingPath, mountCapability); err != nil {
			return nil, err
		}
	}

	if err := os.MkdirAll(targetPath, 0750); err != nil {
		return nil, status.Errorf(codes.Internal, "failed to create target path %s: %v", targetPath, err)
	}
	// Changing the options of a bind mount resets those that are not repeated
	options := append(bindOptions(req), mountCapability.GetMountFlags()...)
	klog.Infof("Mounting %s at %s with options %v", stagingPath, targetPath, options)
	if err := n.Mounter.Mount(stagingPath, targetPath, "", options); err != nil {
		return nil, n.cleanupFailedPublish(targetPath, err)
	}
	return &csi.NodePublishVolumeResponse{}, nil
}

func (n *NodeService) publishBlockVolume(req *csi.NodePublishVolumeRequest) (*csi.NodePublishVolumeResponse, error) {
	device, err := n.findDevice(req.GetVolumeId(), req.GetPublishContext())
	if err != nil {
		return nil, err
	}
	targetPath := req.GetTargetPath()
	klog.Infof("Publishing block volume, device: %s, target path: %s", device, targetPath)
	file, err := os.OpenFile(targetPath, os.O_CREATE, os.FileMode(0644))
	if err != nil {
		return nil, status.Errorf(codes.Internal, "Failed to create targetPath %s, err: %v", targetPath, err)
	}
	file.Close()

	if err := n.Mounter.Mount(device, targetPath, "", bindOptions(req)); err != nil {
		return nil, n.cleanupFailedPublish(targetPath, err)
	}
	return &csi.NodePublishVolumeResponse{}, nil
}

// cleanupFailedPublish removes the target path. A bind mount is made read-only in a second
// step. If that step fails the volume is left mounted for writing, and a retry of the request
// would take it for published.
func (n *NodeService) cleanupFailedPublish(targetPath string, mountErr error) error {
	klog.Errorf("Failed mounting %v", mountErr)
	if err := mount.CleanupMountPoint(targetPath, n.Mounter, false); err != nil {
		return status.Errorf(codes.Internal, "Failed to remove mount target %v, err: %v, mount error: %v", targetPath, err, mountErr)
	}
	return status.Errorf(codes.Internal, "Failed to mount at %v, err: %v", targetPath, mountErr)
}

func (n *NodeService) NodeUnpublishVolume(_ context.Context, req *csi.NodeUnpublishVolumeRequest) (*csi.NodeUnpublishVolumeResponse, error) {
	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "NodeUnpublishVolumeRequest didn't contain required field VolumeId")
	}
	targetPath := req.GetTargetPath()
	if targetPath == "" {
		return nil, status.Error(codes.InvalidArgument, "NodeUnpublishVolumeRequest didn't contain required field TargetPath")
	}
	klog.Infof("Unmounting %s", targetPath)
	if err := mount.CleanupMountPoint(targetPath, n.Mounter, false); err != nil {
		klog.Infof("Failed to unmount")
		return nil, status.Errorf(codes.Internal, "failed to unmount %s: %v", targetPath, err)
	}
	return &csi.NodeUnpublishVolumeResponse{}, nil
}

func (n *NodeService) NodeGetVolumeStats(_ context.Context, req *csi.NodeGetVolumeStatsRequest) (*csi.NodeGetVolumeStatsResponse, error) {
	if len(req.VolumeId) == 0 {
		return nil, status.Error(codes.InvalidArgument, "NodeGetVolumeStats volume ID was empty")
	}

	if len(req.VolumePath) == 0 {
		return nil, status.Error(codes.InvalidArgument, "NodeGetVolumeStats volume path was empty")
	}

	_, err := os.Lstat(req.VolumePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, status.Errorf(codes.NotFound, "Path %s does not exist", req.VolumePath)
		}
		return nil, status.Errorf(codes.Internal, "Unknown error when getting stats on %s: %v", req.VolumePath, err)
	}

	isBlock, err := volumemanager.IsBlockDevice(req.VolumePath)

	if err != nil {
		return nil, status.Errorf(codes.Internal, "Failed to determine whether %s is block device: %v", req.VolumePath, err)
	}

	// If volume is a block device, return only size in bytes.
	if isBlock {
		bcap, err := volumemanager.GetBlockSizeBytes(req.VolumePath)
		if err != nil {
			return nil, status.Errorf(codes.Internal, "Failed to get block size on path %s: %v", req.VolumePath, err)
		}
		return &csi.NodeGetVolumeStatsResponse{
			Usage: []*csi.VolumeUsage{
				{
					Unit:  csi.VolumeUsage_BYTES,
					Total: bcap,
				},
			},
		}, nil
	}

	// We assume filesystem presence on volume as raw block device is ruled out and try to get fs stats
	available, capacity, used, inodesFree, inodes, inodesUsed, err := volumemanager.StatFS(req.VolumePath)

	if err != nil {
		return nil, status.Errorf(codes.Internal, "failed to get fs info on path %s: %v", req.VolumePath, err)
	}

	return &csi.NodeGetVolumeStatsResponse{
		Usage: []*csi.VolumeUsage{
			{
				Unit:      csi.VolumeUsage_BYTES,
				Available: available,
				Total:     capacity,
				Used:      used,
			},
			{
				Unit:      csi.VolumeUsage_INODES,
				Available: inodesFree,
				Total:     inodes,
				Used:      inodesUsed,
			},
		},
	}, nil
}

func (n *NodeService) NodeExpandVolume(_ context.Context, req *csi.NodeExpandVolumeRequest) (*csi.NodeExpandVolumeResponse, error) {
	if req.GetVolumeId() == "" {
		return nil, status.Error(codes.InvalidArgument, "volume ID must be provided")
	}
	volumePath := req.GetVolumePath()
	if len(volumePath) == 0 {
		return nil, status.Error(codes.InvalidArgument, "volume path must be provided")
	}
	if req.GetVolumeCapability().GetBlock() != nil {
		return &csi.NodeExpandVolumeResponse{}, nil
	}
	if err := n.Devices.ResizeFilesystem(volumePath, req.GetVolumeCapability().GetMount().GetFsType()); err != nil {
		return nil, err
	}
	return &csi.NodeExpandVolumeResponse{}, nil
}

func (n *NodeService) NodeGetInfo(context.Context, *csi.NodeGetInfoRequest) (*csi.NodeGetInfoResponse, error) {
	return &csi.NodeGetInfoResponse{
		NodeId:            string(n.nodeId),
		MaxVolumesPerNode: n.MaxVolumesPerNode,
	}, nil
}

func (n *NodeService) NodeGetCapabilities(context.Context, *csi.NodeGetCapabilitiesRequest) (*csi.NodeGetCapabilitiesResponse, error) {
	caps := make([]*csi.NodeServiceCapability, 0, len(NodeCaps))
	for _, c := range NodeCaps {
		caps = append(
			caps,
			&csi.NodeServiceCapability{
				Type: &csi.NodeServiceCapability_Rpc{
					Rpc: &csi.NodeServiceCapability_RPC{
						Type: c,
					},
				},
			},
		)
	}
	return &csi.NodeGetCapabilitiesResponse{Capabilities: caps}, nil
}
