package service

import (
	"fmt"

	ovirtclient "github.com/ovirt/go-ovirt-client/v2"
	"github.com/pkg/errors"
	"golang.org/x/net/context"
)

func isNotFound(err error) bool {
	if err == nil {
		return false
	}
	var e ovirtclient.EngineError
	if errors.As(err, &e) {
		return e.HasCode(ovirtclient.ENotFound)
	}
	return false
}

func diskAttachmentByVmAndDisk(
	ctx context.Context, ovirtClient ovirtclient.Client,
	vmId ovirtclient.VMID, diskId ovirtclient.DiskID,
) (ovirtclient.DiskAttachment, error) {
	attachments, err := ovirtClient.ListDiskAttachments(vmId, ovirtclient.ContextStrategy(ctx))
	if err != nil {
		return nil, fmt.Errorf("failed to get disk attachment by disk %s for VM %s, error: %w", diskId, vmId, err)
	}
	for _, attachment := range attachments {
		if diskId == attachment.DiskID() {
			return attachment, nil
		}
	}
	return nil, nil
}

func getStorageDomainByName(
	ctx context.Context,
	ovirtClient ovirtclient.Client,
	storageDomainName string) (ovirtclient.StorageDomain, error) {
	sds, err := ovirtClient.ListStorageDomains(ovirtclient.ContextStrategy(ctx))
	if err != nil {
		return nil, err
	}
	for _, sd := range sds {
		if sd.Name() == storageDomainName {
			return sd, nil
		}
	}
	return nil, errors.New("No storage domain found")
}

func isFileDomain(storageType ovirtclient.StorageDomainType) bool {
	for _, v := range ovirtclient.FileStorageDomainTypeValues() {
		if storageType == v {
			return true
		}
	}
	return false
}
