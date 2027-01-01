package service

import (
	"fmt"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"golang.org/x/net/context"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog"
)

// ControllerService implements the controller interface
type ControllerService struct {
	backend StorageBackend
}

var ControllerCaps = []csi.ControllerServiceCapability_RPC_Type{
	csi.ControllerServiceCapability_RPC_CREATE_DELETE_VOLUME,
	csi.ControllerServiceCapability_RPC_PUBLISH_UNPUBLISH_VOLUME, // attach/detach
	csi.ControllerServiceCapability_RPC_EXPAND_VOLUME,
}

// CreateVolume creates the disk for the request, unattached from any VM
func (c *ControllerService) CreateVolume(ctx context.Context, req *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
	if len(req.GetName()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "error required request parameter Name was not provided")
	}
	if len(req.GetVolumeCapabilities()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "error required request parameter VolumeCapabilities was not provided")
	}
	if err := checkVolumeCapabilities(req.GetVolumeCapabilities()); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	requiredSize := req.GetCapacityRange().GetRequiredBytes()
	volume, err := c.backend.CreateVolume(ctx, VolumeSpec{
		Name:       req.GetName(),
		SizeBytes:  requiredSize,
		Parameters: req.GetParameters(),
	})
	if err != nil {
		klog.Error(err.Error())
		return nil, err
	}
	// The volume may have been created earlier by a request with another size
	if volume.SizeBytes < requiredSize {
		return nil, status.Errorf(codes.AlreadyExists,
			"volume %s already exists with size %d, which is less than the requested %d",
			req.GetName(), volume.SizeBytes, requiredSize)
	}
	return &csi.CreateVolumeResponse{
		Volume: &csi.Volume{
			CapacityBytes: volume.SizeBytes,
			VolumeId:      volume.ID,
		},
	}, nil
}

// checkVolumeCapabilities returns an error if any of the capabilities is not supported
func checkVolumeCapabilities(capabilities []*csi.VolumeCapability) error {
	for _, capability := range capabilities {
		switch mode := capability.GetAccessMode().GetMode(); mode {
		case csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY,
			csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER:
		default:
			return fmt.Errorf("unsupported access mode %s, currently only RWO is supported", mode)
		}
	}
	return nil
}

// DeleteVolume removed the disk from oVirt
func (c *ControllerService) DeleteVolume(ctx context.Context, req *csi.DeleteVolumeRequest) (*csi.DeleteVolumeResponse, error) {
	if len(req.GetVolumeId()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "error required paramater VolumeId wasn't set")
	}
	if err := c.backend.DeleteVolume(ctx, req.GetVolumeId()); err != nil {
		klog.Error(err.Error())
		return nil, err
	}
	return &csi.DeleteVolumeResponse{}, nil
}

// ControllerPublishVolume takes a volume, which is an oVirt disk, and attaches it to a node, which is an oVirt VM.
// The response tells the node how to find the device, so that the node doesn't have to ask the engine.
func (c *ControllerService) ControllerPublishVolume(
	ctx context.Context, req *csi.ControllerPublishVolumeRequest) (*csi.ControllerPublishVolumeResponse, error) {
	if len(req.GetVolumeId()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "error required request paramater VolumeId wasn't set")
	}
	if len(req.GetNodeId()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "error required request paramater NodeId wasn't set")
	}
	if req.GetVolumeCapability() == nil {
		return nil, status.Error(codes.InvalidArgument, "error required request paramater VolumeCapability wasn't set")
	}
	attachment, err := c.backend.AttachVolume(ctx, req.GetVolumeId(), req.GetNodeId())
	if err != nil {
		klog.Error(err.Error())
		return nil, err
	}
	return &csi.ControllerPublishVolumeResponse{PublishContext: attachment.publishContext()}, nil
}

// ControllerUnpublishVolume detaches the disk from the VM.
func (c *ControllerService) ControllerUnpublishVolume(ctx context.Context, req *csi.ControllerUnpublishVolumeRequest) (*csi.ControllerUnpublishVolumeResponse, error) {
	if len(req.GetVolumeId()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "error required request paramater VolumeId wasn't set")
	}
	if len(req.GetNodeId()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "error required request paramater NodeId wasn't set")
	}
	if err := c.backend.DetachVolume(ctx, req.GetVolumeId(), req.GetNodeId()); err != nil {
		klog.Error(err.Error())
		return nil, err
	}
	return &csi.ControllerUnpublishVolumeResponse{}, nil
}

// ValidateVolumeCapabilities confirms the capabilities if all of them are supported
func (c *ControllerService) ValidateVolumeCapabilities(ctx context.Context, req *csi.ValidateVolumeCapabilitiesRequest) (*csi.ValidateVolumeCapabilitiesResponse, error) {
	if len(req.GetVolumeId()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume ID not provided")
	}
	if len(req.GetVolumeCapabilities()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume capabilities not provided")
	}
	if _, err := c.backend.GetVolume(ctx, req.GetVolumeId()); err != nil {
		return nil, err
	}
	if err := checkVolumeCapabilities(req.GetVolumeCapabilities()); err != nil {
		return &csi.ValidateVolumeCapabilitiesResponse{Message: err.Error()}, nil
	}
	return &csi.ValidateVolumeCapabilitiesResponse{
		Confirmed: &csi.ValidateVolumeCapabilitiesResponse_Confirmed{
			VolumeContext:      req.GetVolumeContext(),
			VolumeCapabilities: req.GetVolumeCapabilities(),
			Parameters:         req.GetParameters(),
		},
	}, nil
}

// ListVolumes - Not implemented yet
func (c *ControllerService) ListVolumes(context.Context, *csi.ListVolumesRequest) (*csi.ListVolumesResponse, error) {
	return nil, status.Error(codes.Unimplemented, "")
}

// GetCapacity - Not implemented yet
func (c *ControllerService) GetCapacity(context.Context, *csi.GetCapacityRequest) (*csi.GetCapacityResponse, error) {
	return nil, status.Error(codes.Unimplemented, "")
}

// CreateSnapshot - Not implemented yet
func (c *ControllerService) CreateSnapshot(context.Context, *csi.CreateSnapshotRequest) (*csi.CreateSnapshotResponse, error) {
	return nil, status.Error(codes.Unimplemented, "")
}

// DeleteSnapshot - Not implemented yet
func (c *ControllerService) DeleteSnapshot(context.Context, *csi.DeleteSnapshotRequest) (*csi.DeleteSnapshotResponse, error) {
	return nil, status.Error(codes.Unimplemented, "")
}

// ListSnapshots - Not implemented yet
func (c *ControllerService) ListSnapshots(context.Context, *csi.ListSnapshotsRequest) (*csi.ListSnapshotsResponse, error) {
	return nil, status.Error(codes.Unimplemented, "")
}

// ControllerExpandVolume grows the disk
func (c *ControllerService) ControllerExpandVolume(ctx context.Context, req *csi.ControllerExpandVolumeRequest) (*csi.ControllerExpandVolumeResponse, error) {
	if len(req.GetVolumeId()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "Volume ID not provided")
	}
	if req.GetCapacityRange() == nil {
		return nil, status.Error(codes.InvalidArgument, "Capacity range not provided")
	}
	newSize := req.GetCapacityRange().GetRequiredBytes()
	volume, err := c.backend.ExpandVolume(ctx, req.GetVolumeId(), newSize)
	if err != nil {
		klog.Error(err.Error())
		return nil, err
	}
	// If this is a raw block device, no expansion is necessary on the node.
	isBlock := req.GetVolumeCapability().GetBlock() != nil
	return &csi.ControllerExpandVolumeResponse{
		CapacityBytes:         volume.SizeBytes,
		NodeExpansionRequired: !isBlock && mayBeExpandedTo(volume.SizeBytes, newSize),
	}, nil
}

// mayBeExpandedTo tells whether a disk of this size may be the result of a request for newSize, so
// that the filesystem has to be expanded on the node. This is also asked for a disk that was large
// enough already: the request may be a retry, and the node may not have done it yet. It does it the
// next time the volume is staged if the volume isn't attached now.
func mayBeExpandedTo(size int64, newSize int64) bool {
	// Disks have whole MiBs, so the size may have been rounded up. The smallest disk was never expanded.
	const mib = 1024 * 1024
	return size > minimumDiskSize && size < newSize+mib
}

// ControllerGetCapabilities - Not implemented yet
func (c *ControllerService) ControllerGetCapabilities(context.Context, *csi.ControllerGetCapabilitiesRequest) (*csi.ControllerGetCapabilitiesResponse, error) {
	caps := make([]*csi.ControllerServiceCapability, 0, len(ControllerCaps))
	for _, capability := range ControllerCaps {
		caps = append(
			caps,
			&csi.ControllerServiceCapability{
				Type: &csi.ControllerServiceCapability_Rpc{
					Rpc: &csi.ControllerServiceCapability_RPC{
						Type: capability,
					},
				},
			},
		)
	}
	return &csi.ControllerGetCapabilitiesResponse{Capabilities: caps}, nil
}
