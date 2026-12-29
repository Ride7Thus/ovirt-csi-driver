package service

import (
	"golang.org/x/net/context"
)

// StorageBackend performs the volume operations of the controller service. The
// CSI layer above it validates requests and builds responses; the backend owns
// everything that talks to the system the disks live in.
//
// All operations are idempotent, because the CSI sidecars repeat them after
// timeouts. Errors should carry a gRPC status code where the CSI specification
// asks for a particular one; codes.NotFound in particular is significant.
type StorageBackend interface {
	// CreateVolume creates a volume and waits until it is usable. If a volume
	// with this name already exists it is returned as is, whatever its size.
	// It returns codes.Aborted if the same volume is already being created.
	CreateVolume(ctx context.Context, spec VolumeSpec) (*Volume, error)
	// GetVolume returns codes.NotFound if the volume does not exist.
	GetVolume(ctx context.Context, volumeID string) (*Volume, error)
	// DeleteVolume succeeds if the volume does not exist.
	DeleteVolume(ctx context.Context, volumeID string) error
	// AttachVolume attaches the volume to the node and describes the attachment.
	// It returns the same description if the volume is already attached to it.
	AttachVolume(ctx context.Context, volumeID string, nodeID string) (*Attachment, error)
	// DetachVolume succeeds if the volume is not attached to the node, including
	// when the volume or the node no longer exists.
	DetachVolume(ctx context.Context, volumeID string, nodeID string) error
	// ExpandVolume grows the volume to at least sizeBytes and returns its new
	// state. It never shrinks a volume.
	ExpandVolume(ctx context.Context, volumeID string, sizeBytes int64) (*Volume, error)
}

// VolumeSpec describes a volume to create.
type VolumeSpec struct {
	Name      string
	SizeBytes int64
	// Parameters are the StorageClass parameters, not interpreted by the CSI layer.
	Parameters map[string]string
}

// Volume is an existing volume.
type Volume struct {
	ID        string
	SizeBytes int64
}

// Attachment tells the node how to find the device of an attached volume.
type Attachment struct {
	// DiskID is the oVirt disk ID. The guest sees it as the device serial number.
	DiskID string
	// DiskInterface is the oVirt disk interface, for example virtio_scsi.
	DiskInterface string
}

// Keys of the publish context passed from ControllerPublishVolume to the node.
const (
	PublishContextDiskID        = "diskId"
	PublishContextDiskInterface = "diskInterface"
)

func (a *Attachment) publishContext() map[string]string {
	return map[string]string{
		PublishContextDiskID:        a.DiskID,
		PublishContextDiskInterface: a.DiskInterface,
	}
}
