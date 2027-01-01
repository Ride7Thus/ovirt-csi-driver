package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/ovirt/csi-driver/pkg/service"
	ovirtclient "github.com/ovirt/go-ovirt-client/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// overrideClient replaces single calls of the mock client.
type overrideClient struct {
	ovirtclient.Client
	createDisk           func(ovirtclient.StorageDomainID, uint64) error
	listDiskAttachments  func(ovirtclient.VMID) ([]ovirtclient.DiskAttachment, error)
	removeDiskAttachment func() error
	test                 func() error
	getDisk              func(ovirtclient.DiskID) (ovirtclient.Disk, error)
	removeDisk           func() error
	storageDomains       []ovirtclient.StorageDomain
}

func (c *overrideClient) ListStorageDomains(retries ...ovirtclient.RetryStrategy) (ovirtclient.StorageDomainList, error) {
	if c.storageDomains != nil {
		return c.storageDomains, nil
	}
	return c.Client.ListStorageDomains(retries...)
}

func (c *overrideClient) CreateDisk(
	domain ovirtclient.StorageDomainID, format ovirtclient.ImageFormat, size uint64,
	params ovirtclient.CreateDiskOptionalParameters, retries ...ovirtclient.RetryStrategy,
) (ovirtclient.Disk, error) {
	if c.createDisk != nil {
		if err := c.createDisk(domain, size); err != nil {
			return nil, err
		}
	}
	return c.Client.CreateDisk(domain, format, size, params, retries...)
}

func (c *overrideClient) ListDiskAttachments(vm ovirtclient.VMID, retries ...ovirtclient.RetryStrategy) ([]ovirtclient.DiskAttachment, error) {
	if c.listDiskAttachments != nil {
		return c.listDiskAttachments(vm)
	}
	return c.Client.ListDiskAttachments(vm, retries...)
}

func (c *overrideClient) RemoveDiskAttachment(vm ovirtclient.VMID, id ovirtclient.DiskAttachmentID, retries ...ovirtclient.RetryStrategy) error {
	if c.removeDiskAttachment != nil {
		return c.removeDiskAttachment()
	}
	return c.Client.RemoveDiskAttachment(vm, id, retries...)
}

func (c *overrideClient) Test(retries ...ovirtclient.RetryStrategy) error {
	if c.test != nil {
		return c.test()
	}
	return c.Client.Test(retries...)
}

func (c *overrideClient) GetDisk(id ovirtclient.DiskID, retries ...ovirtclient.RetryStrategy) (ovirtclient.Disk, error) {
	if c.getDisk != nil {
		return c.getDisk(id)
	}
	return c.Client.GetDisk(id, retries...)
}

func (c *overrideClient) RemoveDisk(id ovirtclient.DiskID, retries ...ovirtclient.RetryStrategy) error {
	if c.removeDisk != nil {
		return c.removeDisk()
	}
	return c.Client.RemoveDisk(id, retries...)
}

// notFoundError returns the error that the client reports for a missing object.
func notFoundError(t *testing.T, client ovirtclient.Client) error {
	t.Helper()
	_, err := client.GetVM("no-such-vm")
	if !ovirtclient.HasErrorCode(err, ovirtclient.ENotFound) {
		t.Fatalf("unexpected error for a missing VM: %v", err)
	}
	return err
}

func writerCapability(mount *csi.VolumeCapability_MountVolume) *csi.VolumeCapability {
	if mount == nil {
		mount = &csi.VolumeCapability_MountVolume{FsType: "ext4"}
	}
	return &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Mount{Mount: mount},
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
	}
}

func createRequest(name string, parameters map[string]string) *csi.CreateVolumeRequest {
	return &csi.CreateVolumeRequest{
		Name:               name,
		CapacityRange:      &csi.CapacityRange{RequiredBytes: 1 << 30},
		Parameters:         parameters,
		VolumeCapabilities: []*csi.VolumeCapability{writerCapability(nil)},
	}
}

func storageDomainName(t *testing.T, helper ovirtclient.TestHelper) string {
	t.Helper()
	domain, err := helper.GetClient().GetStorageDomain(helper.GetStorageDomainID())
	if err != nil {
		t.Fatal(err)
	}
	return domain.Name()
}

func TestCreateVolumeThinProvisioning(t *testing.T) {
	helper := getMockHelper(t)
	driver := service.NewOvirtCSIDriver(helper.GetClient(), "")
	for _, tc := range []struct {
		name       string
		value      *string
		wantSparse bool
		wantCode   codes.Code
	}{
		{name: "not set", wantSparse: true},
		{name: "empty", value: new(string), wantSparse: true},
		{name: "true", value: ptr("true"), wantSparse: true},
		{name: "false", value: ptr("false"), wantSparse: false},
		{name: "invalid", value: ptr("maybe"), wantCode: codes.InvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parameters := map[string]string{service.ParameterStorageDomainName: storageDomainName(t, helper)}
			if tc.value != nil {
				parameters[service.ParameterThinProvisioning] = *tc.value
			}
			response, err := driver.CreateVolume(context.Background(), createRequest(tc.name, parameters))
			if status.Code(err) != tc.wantCode {
				t.Fatalf("got error %v, want code %s", err, tc.wantCode)
			}
			if err != nil {
				return
			}
			disk, err := helper.GetClient().GetDisk(ovirtclient.DiskID(response.Volume.VolumeId))
			if err != nil {
				t.Fatal(err)
			}
			if disk.Sparse() != tc.wantSparse {
				t.Fatalf("sparse is %v, want %v", disk.Sparse(), tc.wantSparse)
			}
		})
	}
}

func ptr(s string) *string { return &s }

func TestCreateVolumeExisting(t *testing.T) {
	helper := getMockHelper(t)
	driver := service.NewOvirtCSIDriver(helper.GetClient(), "")
	parameters := map[string]string{service.ParameterStorageDomainName: storageDomainName(t, helper)}

	first, err := driver.CreateVolume(context.Background(), createRequest("pvc", parameters))
	if err != nil {
		t.Fatal(err)
	}
	second, err := driver.CreateVolume(context.Background(), createRequest("pvc", parameters))
	if err != nil || second.Volume.VolumeId != first.Volume.VolumeId {
		t.Fatalf("a repeated request returned %v, %v; want volume %s", second, err, first.Volume.VolumeId)
	}
	larger := createRequest("pvc", parameters)
	larger.CapacityRange.RequiredBytes *= 2
	if _, err := driver.CreateVolume(context.Background(), larger); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("got %v for a larger size, want %s", err, codes.AlreadyExists)
	}
}

// barrier blocks until count callers have arrived. If they don't, it reports an error.
func barrier(count int) func() error {
	var arrived sync.WaitGroup
	arrived.Add(count)
	all := make(chan struct{})
	go func() { arrived.Wait(); close(all) }()
	return func() error {
		arrived.Done()
		select {
		case <-all:
			return nil
		case <-time.After(10 * time.Second):
			return errors.New("the other disks are not created concurrently")
		}
	}
}

func createConcurrently(t *testing.T, driver *service.OvirtCSIDriver, count int, parameters map[string]string) {
	t.Helper()
	results := make(chan error, count)
	for i := 0; i < count; i++ {
		request := createRequest(fmt.Sprintf("pvc-%d", i), parameters)
		go func() {
			_, err := driver.CreateVolume(context.Background(), request)
			results <- err
		}()
	}
	for i := 0; i < count; i++ {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
}

func TestCreateVolumesConcurrently(t *testing.T) {
	const count = 3
	helper := getMockHelper(t)
	wait := barrier(count)
	client := &overrideClient{
		Client:     helper.GetClient(),
		createDisk: func(ovirtclient.StorageDomainID, uint64) error { return wait() },
	}
	createConcurrently(t, service.NewOvirtCSIDriver(client, ""), count,
		map[string]string{service.ParameterStorageDomainName: storageDomainName(t, helper)})
}

func TestCreateSameVolumeConcurrently(t *testing.T) {
	helper := getMockHelper(t)
	started, proceed := make(chan struct{}), make(chan struct{})
	client := &overrideClient{
		Client: helper.GetClient(),
		createDisk: func(ovirtclient.StorageDomainID, uint64) error {
			close(started)
			<-proceed
			return nil
		},
	}
	driver := service.NewOvirtCSIDriver(client, "")
	request := createRequest("pvc", map[string]string{service.ParameterStorageDomainName: storageDomainName(t, helper)})

	first := make(chan error, 1)
	go func() {
		_, err := driver.CreateVolume(context.Background(), request)
		first <- err
	}()
	<-started
	if _, err := driver.CreateVolume(context.Background(), request); status.Code(err) != codes.Aborted {
		t.Errorf("got %v while the volume is being created, want %s", err, codes.Aborted)
	}
	close(proceed)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if _, err := driver.CreateVolume(context.Background(), request); err != nil {
		t.Fatalf("a retry after the volume was created failed: %v", err)
	}
	disks, err := helper.GetClient().ListDisksByAlias("pvc")
	if err != nil || len(disks) != 1 {
		t.Fatalf("got disks %v, %v; want one", disks, err)
	}
}

// TestCreateVolumesSpreadAcrossDiskProfile checks what the former global mutex was for:
// a burst of requests has to use all the storage domains of the disk profile.
func TestCreateVolumesSpreadAcrossDiskProfile(t *testing.T) {
	const count = 4
	helper := getMockHelper(t)
	domains, err := helper.GetClient().ListStorageDomains()
	if err != nil || len(domains) != 2 {
		t.Fatalf("got storage domains %v, %v; want two", domains, err)
	}
	// The mock client gives all its storage domains the same name, unlike the engine
	for i := range domains {
		domains[i] = &namedStorageDomain{StorageDomain: domains[i], name: fmt.Sprintf("domain-%d", i)}
	}
	useFakeEngineREST(t, domains)

	var lock sync.Mutex
	disksByDomain := map[ovirtclient.StorageDomainID]int{}
	wait := barrier(count)
	client := &overrideClient{
		Client:         helper.GetClient(),
		storageDomains: domains,
		createDisk: func(domain ovirtclient.StorageDomainID, _ uint64) error {
			lock.Lock()
			disksByDomain[domain]++
			lock.Unlock()
			return wait()
		},
	}
	createConcurrently(t, service.NewOvirtCSIDriver(client, ""), count,
		map[string]string{service.ParameterDiskProfileName: "profile"})
	for _, domain := range domains {
		if disksByDomain[domain.ID()] != count/2 {
			t.Fatalf("disks are not spread evenly: %v", disksByDomain)
		}
	}
}

type namedStorageDomain struct {
	ovirtclient.StorageDomain
	name string
}

func (d *namedStorageDomain) Name() string { return d.name }

// useFakeEngineREST serves the requests that select a storage domain by disk profile. All
// the domains always have the same free space, like in an engine that didn't update it yet.
func useFakeEngineREST(t *testing.T, domains []ovirtclient.StorageDomain) {
	t.Helper()
	var profiles, storageDomains []map[string]interface{}
	for _, domain := range domains {
		profiles = append(profiles, map[string]interface{}{
			"name": "profile", "storage_domain": map[string]string{"id": string(domain.ID())},
		})
		storageDomains = append(storageDomains, map[string]interface{}{
			"id": string(domain.ID()), "name": domain.Name(), "external_status": "ok", "available": "1099511627776",
		})
	}
	mux := http.NewServeMux()
	for path, body := range map[string]interface{}{
		"/ovirt-engine/sso/oauth/token":    map[string]string{"access_token": "token"},
		"/ovirt-engine/api":                map[string]string{"product_info": "oVirt"},
		"/ovirt-engine/api/diskprofiles":   map[string]interface{}{"disk_profile": profiles},
		"/ovirt-engine/api/storagedomains": map[string]interface{}{"storage_domain": storageDomains},
	} {
		mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(body) })
	}
	server := httptest.NewTLSServer(mux)
	t.Cleanup(server.Close)

	configFile := filepath.Join(t.TempDir(), "ovirt-config.yaml")
	content := fmt.Sprintf("ovirt_url: %s/ovirt-engine/api\novirt_username: admin@internal\novirt_password: secret\novirt_insecure: true\n", server.URL)
	if err := os.WriteFile(configFile, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OVIRT_CONFIG", configFile)
}

func TestControllerPublishVolumeContext(t *testing.T) {
	helper := getMockHelper(t)
	request := &csi.ControllerPublishVolumeRequest{VolumeCapability: writerCapability(nil)}
	if _, _, err := publishTestVolume(helper, request); err != nil {
		t.Fatal(err)
	}
	// The disk is attached now, so these requests find an existing attachment.
	driver := service.NewOvirtCSIDriver(helper.GetClient(), "")
	for i := 0; i < 2; i++ {
		response, err := driver.ControllerPublishVolume(context.Background(), request)
		if err != nil {
			t.Fatal(err)
		}
		assertPublishContext(t, response.PublishContext, request.VolumeId)
	}
	// And this one creates it.
	if _, err := driver.ControllerUnpublishVolume(context.Background(), &csi.ControllerUnpublishVolumeRequest{
		VolumeId: request.VolumeId, NodeId: request.NodeId,
	}); err != nil {
		t.Fatal(err)
	}
	response, err := driver.ControllerPublishVolume(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	assertPublishContext(t, response.PublishContext, request.VolumeId)
}

func assertPublishContext(t *testing.T, publishContext map[string]string, diskID string) {
	t.Helper()
	if len(publishContext) != 2 || publishContext["diskId"] != diskID || publishContext["diskInterface"] != "virtio_scsi" {
		t.Fatalf("unexpected publish context %v for disk %s", publishContext, diskID)
	}
}

func TestControllerPublishVolumeNotFound(t *testing.T) {
	helper := getMockHelper(t)
	driver := service.NewOvirtCSIDriver(helper.GetClient(), "")
	_, err := driver.ControllerPublishVolume(context.Background(), &csi.ControllerPublishVolumeRequest{
		VolumeId: "disk", NodeId: "no-such-vm", VolumeCapability: writerCapability(nil),
	})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("got %v, want %s", err, codes.NotFound)
	}
}

func TestControllerUnpublishVolumeFromRemovedVM(t *testing.T) {
	helper := getMockHelper(t)
	notFound := notFoundError(t, helper.GetClient())
	request := &csi.ControllerPublishVolumeRequest{VolumeCapability: writerCapability(nil)}
	vmID, diskID, err := publishTestVolume(helper, request)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name     string
		vmID     ovirtclient.VMID
		client   *overrideClient
		wantCode codes.Code
	}{
		{name: "VM not found", vmID: "no-such-vm", client: &overrideClient{}},
		{name: "engine lists no attachments for a missing VM", vmID: "no-such-vm", client: &overrideClient{
			listDiskAttachments: func(ovirtclient.VMID) ([]ovirtclient.DiskAttachment, error) { return nil, nil },
		}},
		{name: "VM removed while detaching", vmID: vmID, client: &overrideClient{
			removeDiskAttachment: func() error { return notFound },
		}},
		// A proxy may answer 404 for a whole engine that is down.
		{name: "everything is not found", vmID: vmID, wantCode: codes.Unavailable, client: &overrideClient{
			listDiskAttachments: func(ovirtclient.VMID) ([]ovirtclient.DiskAttachment, error) { return nil, notFound },
			test:                func() error { return notFound },
		}},
		{name: "other error", vmID: vmID, wantCode: codes.Unknown, client: &overrideClient{
			listDiskAttachments: func(ovirtclient.VMID) ([]ovirtclient.DiskAttachment, error) {
				return nil, errors.New("internal server error")
			},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.client.Client = helper.GetClient()
			_, err := service.NewOvirtCSIDriver(tc.client, "").ControllerUnpublishVolume(context.Background(),
				&csi.ControllerUnpublishVolumeRequest{VolumeId: string(diskID), NodeId: string(tc.vmID)})
			if status.Code(err) != tc.wantCode {
				t.Fatalf("got %v, want code %s", err, tc.wantCode)
			}
		})
	}
	if _, err := helper.GetClient().GetDisk(diskID); err != nil {
		t.Fatalf("the disk is gone: %v", err)
	}
}

func TestDeleteVolumeWhenEngineIsNotFound(t *testing.T) {
	helper := getMockHelper(t)
	notFound := notFoundError(t, helper.GetClient())
	client := &overrideClient{
		Client:  helper.GetClient(),
		getDisk: func(ovirtclient.DiskID) (ovirtclient.Disk, error) { return nil, notFound },
		test:    func() error { return notFound },
	}
	_, err := service.NewOvirtCSIDriver(client, "").DeleteVolume(context.Background(), &csi.DeleteVolumeRequest{VolumeId: "disk"})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("got %v, want %s", err, codes.Unavailable)
	}
}

// The engine removes a disk after it answers. A repeated request still finds the disk, and the disk
// may be gone when it is asked to remove it.
func TestDeleteVolumeRemovedMeanwhile(t *testing.T) {
	helper := getMockHelper(t)
	notFound := notFoundError(t, helper.GetClient())
	created, err := createTestVolume(helper, service.NewOvirtCSIDriver(helper.GetClient(), ""))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		client   *overrideClient
		wantCode codes.Code
	}{
		{name: "removed", client: &overrideClient{removeDisk: func() error { return notFound }}},
		{name: "everything is not found", wantCode: codes.Unavailable, client: &overrideClient{
			removeDisk: func() error { return notFound },
			test:       func() error { return notFound },
		}},
		{name: "other error", wantCode: codes.Unknown, client: &overrideClient{
			removeDisk: func() error { return errors.New("internal server error") },
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.client.Client = helper.GetClient()
			_, err := service.NewOvirtCSIDriver(tc.client, "").DeleteVolume(context.Background(),
				&csi.DeleteVolumeRequest{VolumeId: created.GetVolume().GetVolumeId()})
			if status.Code(err) != tc.wantCode {
				t.Fatalf("got %v, want code %s", err, tc.wantCode)
			}
		})
	}
}

// thinDisk takes up less space than its size, unlike the disks of the mock client.
type thinDisk struct {
	ovirtclient.Disk
	totalSize uint64
}

func (d *thinDisk) TotalSize() uint64 { return d.totalSize }

func TestControllerExpandVolumeComparesProvisionedSize(t *testing.T) {
	helper := getMockHelper(t)
	created, err := createTestVolume(helper, service.NewOvirtCSIDriver(helper.GetClient(), ""))
	if err != nil {
		t.Fatal(err)
	}
	size := created.Volume.CapacityBytes
	client := &overrideClient{Client: helper.GetClient()}
	client.getDisk = func(id ovirtclient.DiskID) (ovirtclient.Disk, error) {
		disk, err := helper.GetClient().GetDisk(id)
		// With snapshots the disk may take up more space than its size
		return &thinDisk{Disk: disk, totalSize: 10 * uint64(size)}, err
	}
	driver := service.NewOvirtCSIDriver(client, "")
	// The second request is a retry: the node still may have to expand the filesystem.
	for i := 0; i < 2; i++ {
		response, err := driver.ControllerExpandVolume(context.Background(), &csi.ControllerExpandVolumeRequest{
			VolumeId: created.Volume.VolumeId, CapacityRange: &csi.CapacityRange{RequiredBytes: 2 * size},
		})
		if err != nil {
			t.Fatal(err)
		}
		if response.CapacityBytes != 2*size || !response.NodeExpansionRequired {
			t.Fatalf("unexpected response %v", response)
		}
	}
	disk, err := helper.GetClient().GetDisk(ovirtclient.DiskID(created.Volume.VolumeId))
	if err != nil || disk.ProvisionedSize() != uint64(2*size) {
		t.Fatalf("the disk was not expanded: %v, %v", disk, err)
	}
}

func TestControllerExpandBlockVolume(t *testing.T) {
	helper := getMockHelper(t)
	driver := service.NewOvirtCSIDriver(helper.GetClient(), "")
	created, err := createTestVolume(helper, driver)
	if err != nil {
		t.Fatal(err)
	}
	response, err := driver.ControllerExpandVolume(context.Background(), &csi.ControllerExpandVolumeRequest{
		VolumeId:         created.Volume.VolumeId,
		CapacityRange:    &csi.CapacityRange{RequiredBytes: 2 * created.Volume.CapacityBytes},
		VolumeCapability: &csi.VolumeCapability{AccessType: &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}}},
	})
	if err != nil || response.NodeExpansionRequired {
		t.Fatalf("got %v, %v; a block volume needs no expansion on the node", response, err)
	}
}
