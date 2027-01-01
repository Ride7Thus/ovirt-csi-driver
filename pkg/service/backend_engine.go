package service

import (
	"fmt"
	"strconv"
	"sync"

	"github.com/ovirt/csi-driver/pkg/config"
	"github.com/ovirt/csi-driver/pkg/ovirt/diskprofile"
	ovirtclient "github.com/ovirt/go-ovirt-client/v2"
	"golang.org/x/net/context"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog"
)

const (
	ParameterDiskProfileName              = "diskProfileName"
	ParameterStorageDomainSelectionPolicy = "storageDomainSelectionPolicy"
	ParameterStorageDomainName            = "storageDomainName"
	ParameterThinProvisioning             = "thinProvisioning"
	minimumDiskSize                       = 1 * 1024 * 1024
)

// engineBackend works directly with the oVirt engine.
type engineBackend struct {
	ovirtClient ovirtclient.Client
	domains     *diskprofile.Selector

	// creating holds the names of the volumes that are being created. The engine
	// does not enforce unique disk names, so two concurrent requests for the same
	// name could otherwise both find no disk and create one each.
	creatingLock sync.Mutex
	creating     map[string]struct{}
}

var _ StorageBackend = &engineBackend{}

func newEngineBackend(ovirtClient ovirtclient.Client) *engineBackend {
	return &engineBackend{
		ovirtClient: ovirtClient,
		domains:     diskprofile.NewSelector(),
		creating:    map[string]struct{}{},
	}
}

func (b *engineBackend) beginCreate(name string) bool {
	b.creatingLock.Lock()
	defer b.creatingLock.Unlock()
	if _, busy := b.creating[name]; busy {
		return false
	}
	b.creating[name] = struct{}{}
	return true
}

func (b *engineBackend) endCreate(name string) {
	b.creatingLock.Lock()
	defer b.creatingLock.Unlock()
	delete(b.creating, name)
}

func (b *engineBackend) CreateVolume(ctx context.Context, spec VolumeSpec) (*Volume, error) {
	thinProvisioning, err := parseThinProvisioning(spec.Parameters)
	if err != nil {
		return nil, err
	}
	if err := validateStorageDomainParameters(spec.Parameters); err != nil {
		return nil, err
	}

	if !b.beginCreate(spec.Name) {
		return nil, status.Errorf(codes.Aborted, "disk %s is already being created", spec.Name)
	}
	defer b.endCreate(spec.Name)

	disk, err := b.findDiskByName(ctx, spec.Name)
	if err != nil {
		return nil, err
	}
	if disk != nil {
		klog.Infof("Disk %s already exists with status %s", spec.Name, disk.Status())
		if disk.Status() != ovirtclient.DiskStatusOK {
			disk, err = b.ovirtClient.WaitForDiskOK(
				disk.ID(),
				ovirtclient.AutoRetry(),
				ovirtclient.ExponentialBackoff(1),
				ovirtclient.ContextStrategy(ctx))
			if err != nil {
				return nil, fmt.Errorf("existing disk %s is not usable, error: %w", spec.Name, err)
			}
		}
		return volumeFromDisk(disk), nil
	}

	size := spec.SizeBytes
	if size < minimumDiskSize {
		size = minimumDiskSize
	}
	storageDomainName, release, err := b.selectStorageDomain(spec.Parameters, size)
	if err != nil {
		return nil, err
	}
	// CreateDisk returns when the disk is allocated. Until then the free space
	// reported by the engine does not account for it, so keep it reserved.
	defer release()

	disk, err = b.createDisk(ctx, spec.Name, storageDomainName, size, thinProvisioning)
	if err != nil {
		return nil, err
	}
	return volumeFromDisk(disk), nil
}

func (b *engineBackend) findDiskByName(ctx context.Context, name string) (ovirtclient.Disk, error) {
	disks, err := b.ovirtClient.ListDisksByAlias(name, ovirtclient.ContextStrategy(ctx))
	if err != nil {
		return nil, fmt.Errorf("error while finding disk %s by name, error: %w", name, err)
	}
	switch len(disks) {
	case 0:
		return nil, nil
	case 1:
		return disks[0], nil
	default:
		return nil, fmt.Errorf(
			"found more then one disk with the name %s,"+
				"please contanct the oVirt admin to check the name duplication", name)
	}
}

func (b *engineBackend) createDisk(
	ctx context.Context, diskName string, storageDomainName string,
	size int64, thinProvisioning bool) (ovirtclient.Disk, error) {
	klog.Infof("Creating disk %s for storage domain %s", diskName, storageDomainName)
	params, err := ovirtclient.CreateDiskParams().WithSparse(thinProvisioning)
	if err != nil {
		return nil, err
	}
	params, err = params.WithAlias(diskName)
	if err != nil {
		return nil, err
	}

	sd, err := getStorageDomainByName(ctx, b.ovirtClient, storageDomainName)
	if err != nil {
		return nil, fmt.Errorf("failed searching for storage domain with name %s, error: %w", storageDomainName, err)
	}
	imageFormat := handleCreateVolumeImageFormat(sd.StorageType(), thinProvisioning)

	disk, err := b.ovirtClient.CreateDisk(
		sd.ID(),
		imageFormat,
		uint64(size),
		params,
		ovirtclient.ContextStrategy(ctx))
	if err != nil {
		return nil, fmt.Errorf("creating oVirt disk %s, error: %w", diskName, err)
	}
	klog.Infof("Finished creating disk %s for storage domain %s", diskName, sd.Name())
	return disk, nil
}

func (b *engineBackend) GetVolume(ctx context.Context, volumeID string) (*Volume, error) {
	disk, err := b.ovirtClient.GetDisk(ovirtclient.DiskID(volumeID), ovirtclient.ContextStrategy(ctx))
	if err != nil {
		if isNotFound(err) {
			return nil, status.Errorf(codes.NotFound, "disk %s wasn't found", volumeID)
		}
		return nil, status.Errorf(codes.Internal, "error while finding disk %s, error: %v", volumeID, err)
	}
	return volumeFromDisk(disk), nil
}

func (b *engineBackend) DeleteVolume(ctx context.Context, volumeID string) error {
	klog.Infof("Removing disk %s", volumeID)
	diskID := ovirtclient.DiskID(volumeID)

	// idempotence first - if the disk doesn't exist we're done
	_, err := b.ovirtClient.GetDisk(diskID, ovirtclient.ContextStrategy(ctx))
	if err != nil {
		if isNotFound(err) {
			klog.Infof("Disk %s doesn't exist, nothing to remove", volumeID)
			return b.confirmNotFound(ctx)
		}
		return fmt.Errorf("error while finding disk %s by id, error: %w", volumeID, err)
	}

	err = b.ovirtClient.RemoveDisk(diskID, ovirtclient.ContextStrategy(ctx))
	if err != nil {
		if isNotFound(err) {
			klog.Infof("Disk %s was removed by an earlier request", volumeID)
			return b.confirmNotFound(ctx)
		}
		return fmt.Errorf("failed removing disk %s by id, error: %w", volumeID, err)
	}
	klog.Infof("Finished removing disk %s", volumeID)
	return nil
}

func (b *engineBackend) AttachVolume(ctx context.Context, volumeID string, nodeID string) (*Attachment, error) {
	diskID, vmID := ovirtclient.DiskID(volumeID), ovirtclient.VMID(nodeID)
	klog.Infof("Attaching Disk %s to VM %s", diskID, vmID)
	attachment, err := diskAttachmentByVmAndDisk(ctx, b.ovirtClient, vmID, diskID)
	if err != nil {
		if isNotFound(err) {
			return nil, status.Errorf(codes.NotFound, "VM %s wasn't found: %v", vmID, err)
		}
		return nil, fmt.Errorf("failed finding disk attachment, error: %w", err)
	}
	if attachment != nil {
		klog.Infof("Disk %s is already attached to VM %s, returning OK", diskID, vmID)
		return describeAttachment(attachment), nil
	}

	params, err := ovirtclient.CreateDiskAttachmentParams().WithActive(true)
	if err != nil {
		return nil, err
	}
	params, err = params.WithBootable(false)
	if err != nil {
		return nil, err
	}
	attachment, err = b.ovirtClient.CreateDiskAttachment(
		vmID,
		diskID,
		ovirtclient.DiskInterfaceVirtIOSCSI,
		params,
		ovirtclient.ContextStrategy(ctx))
	if err != nil {
		if isNotFound(err) {
			return nil, status.Errorf(codes.NotFound, "disk %s or VM %s wasn't found: %v", diskID, vmID, err)
		}
		return nil, fmt.Errorf("failed creating disk attachment, error: %w", err)
	}
	klog.Infof("Attached Disk %v to VM %s", diskID, vmID)
	return describeAttachment(attachment), nil
}

func (b *engineBackend) DetachVolume(ctx context.Context, volumeID string, nodeID string) error {
	diskID, vmID := ovirtclient.DiskID(volumeID), ovirtclient.VMID(nodeID)
	klog.Infof("Detaching Disk %s from VM %s", diskID, vmID)
	// The engine lists no attachments for a VM that doesn't exist, but a proper
	// "not found" answer has to mean the same: a removed VM holds no disks.
	attachment, err := diskAttachmentByVmAndDisk(ctx, b.ovirtClient, vmID, diskID)
	if err != nil {
		if isNotFound(err) {
			klog.Infof("VM %s doesn't exist, disk %s can't be attached to it", vmID, diskID)
			return b.confirmNotFound(ctx)
		}
		return fmt.Errorf("failed finding disk attachment, error: %w", err)
	}
	if attachment == nil {
		klog.Infof("Disk attachment %s for VM %s already detached, returning OK", diskID, vmID)
		return nil
	}
	err = b.ovirtClient.RemoveDiskAttachment(vmID, attachment.ID(), ovirtclient.ContextStrategy(ctx))
	if err != nil {
		if isNotFound(err) {
			klog.Infof("Disk %s was detached from VM %s by someone else", diskID, vmID)
			return b.confirmNotFound(ctx)
		}
		return fmt.Errorf("failed removing disk attachment %s, error: %w", attachment.ID(), err)
	}
	return nil
}

// confirmNotFound is called before "not found" is reported as success. A web
// server in front of an engine that is starting up can answer 404 to every
// request. Reporting a disk as detached or removed because of that can't be
// undone: Kubernetes forgets about it and never retries.
func (b *engineBackend) confirmNotFound(ctx context.Context) error {
	if err := b.ovirtClient.Test(ovirtclient.ContextStrategy(ctx)); err != nil {
		return status.Errorf(codes.Unavailable, "oVirt engine is not available: %v", err)
	}
	return nil
}

func (b *engineBackend) ExpandVolume(ctx context.Context, volumeID string, sizeBytes int64) (*Volume, error) {
	klog.Infof("Expanding volume %v to %v bytes.", volumeID, sizeBytes)
	volume, err := b.GetVolume(ctx, volumeID)
	if err != nil {
		return nil, err
	}
	// According to the CSI spec, if the volume is already larger than or equal to the target capacity of
	// the expansion request, the plugin SHOULD reply 0 OK.
	if volume.SizeBytes >= sizeBytes {
		klog.Infof("Volume %s of size %d is not smaller than requested size %d, no need to extend",
			volumeID, volume.SizeBytes, sizeBytes)
		return volume, nil
	}
	params, err := ovirtclient.UpdateDiskParams().WithProvisionedSize(uint64(sizeBytes))
	if err != nil {
		return nil, err
	}
	_, err = b.ovirtClient.UpdateDisk(ovirtclient.DiskID(volumeID), params, ovirtclient.ContextStrategy(ctx))
	if err != nil {
		return nil, status.Errorf(codes.ResourceExhausted, "failed to expand volume %s: %v", volumeID, err)
	}
	klog.Infof("Expanded Disk %v to %v bytes", volumeID, sizeBytes)
	return &Volume{ID: volumeID, SizeBytes: sizeBytes}, nil
}

// volumeFromDisk uses the provisioned size, which is the size of the device in
// the VM. The total size is the space the disk and its snapshots take up.
func volumeFromDisk(disk ovirtclient.Disk) *Volume {
	return &Volume{ID: string(disk.ID()), SizeBytes: int64(disk.ProvisionedSize())}
}

func describeAttachment(attachment ovirtclient.DiskAttachment) *Attachment {
	return &Attachment{
		DiskID:        string(attachment.DiskID()),
		DiskInterface: string(attachment.DiskInterface()),
	}
}

func parseThinProvisioning(parameters map[string]string) (bool, error) {
	value := parameters[ParameterThinProvisioning]
	if value == "" {
		// In case thin provisioning is not set, we default to true
		return true, nil
	}
	thinProvisioning, err := strconv.ParseBool(value)
	if err != nil {
		return false, status.Errorf(codes.InvalidArgument,
			"failed to parse storage class field %s, expected 'true' or 'false' but got %s",
			ParameterThinProvisioning, value)
	}
	return thinProvisioning, nil
}

func handleCreateVolumeImageFormat(
	storageType ovirtclient.StorageDomainType,
	thinProvisioning bool) ovirtclient.ImageFormat {
	// Use COW disk format only when thin provisioning is requested and storage domain
	// is a non file storage type (for example ISCSI)
	if !isFileDomain(storageType) && thinProvisioning {
		return ovirtclient.ImageFormatCow
	} else {
		return ovirtclient.ImageFormatRaw
	}
}

func validateStorageDomainParameters(parameters map[string]string) error {
	hasDomain := parameters[ParameterStorageDomainName] != ""
	hasProfile := parameters[ParameterDiskProfileName] != ""
	if hasDomain && hasProfile {
		return status.Error(codes.InvalidArgument, "error: you cannot specify both storageDomainName and diskProfileName")
	}
	if !hasDomain && !hasProfile {
		return status.Error(codes.InvalidArgument, "error: you must specify either storageDomainName or diskProfileName")
	}
	return nil
}

// selectStorageDomain returns the storage domain for a new disk. The caller must
// call release once the disk is allocated or its creation failed.
func (b *engineBackend) selectStorageDomain(parameters map[string]string, size int64) (name string, release func(), err error) {
	if name := parameters[ParameterStorageDomainName]; name != "" {
		klog.Infof("using storageDomainName %s", name)
		return name, func() {}, nil
	}

	diskProfileName := parameters[ParameterDiskProfileName]
	klog.Infof("finding a storageDomain for disk profile %s", diskProfileName)
	ovirtConfig, err := config.GetOvirtConfig()
	if err != nil {
		return "", nil, fmt.Errorf("error getting ovirt config: %v", err)
	}
	return b.domains.Reserve(ovirtConfig, diskProfileName, parameters[ParameterStorageDomainSelectionPolicy], size)
}
