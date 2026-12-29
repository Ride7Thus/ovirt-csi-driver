// Package sanity runs csi-sanity against the driver. The controller works with a mock
// oVirt engine. The node has no oVirt client at all, and its mounts are fake.
package sanity

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/kubernetes-csi/csi-test/v3/pkg/sanity"
	"github.com/ovirt/csi-driver/pkg/service"
	ovirtclientlog "github.com/ovirt/go-ovirt-client-log/v3"
	ovirtclient "github.com/ovirt/go-ovirt-client/v2"
	"k8s.io/utils/mount"
)

// devices pretends that every disk is there and formatted.
type devices struct{}

func (devices) FindDevice(diskID string, _ string) (string, error) { return "/dev/" + diskID, nil }
func (devices) GetFilesystem(string) (string, error)               { return "ext4", nil }
func (devices) MakeFilesystem(string, string) error                { return nil }
func (devices) ResizeFilesystem(string, string) error              { return nil }

// controller adds the StorageClass parameters to the only request that csi-test v3
// sends without them, in its ExpandVolume test.
type controller struct {
	csi.ControllerServer
	parameters map[string]string
}

func (c *controller) CreateVolume(ctx context.Context, req *csi.CreateVolumeRequest) (*csi.CreateVolumeResponse, error) {
	if len(req.Parameters) == 0 && strings.HasPrefix(req.Name, "sanity-expand-volume") {
		req.Parameters = c.parameters
	}
	return c.ControllerServer.CreateVolume(ctx, req)
}

func TestSanity(t *testing.T) {
	helper, err := ovirtclient.NewTestHelper("https://localhost/ovirt-engine/api", "admin@internal", "",
		nil, ovirtclient.TLS().Insecure(), true, ovirtclientlog.NewNOOPLogger())
	if err != nil {
		t.Fatal(err)
	}
	client := helper.GetClient()
	vm, err := client.CreateVM(helper.GetClusterID(), helper.GetBlankTemplateID(), "node", nil)
	if err != nil {
		t.Fatal(err)
	}
	domain, err := client.GetStorageDomain(helper.GetStorageDomainID())
	if err != nil {
		t.Fatal(err)
	}

	// Unix socket paths are limited to about 100 characters, t.TempDir() may be longer
	directory, err := os.MkdirTemp("", "csi")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(directory)
	controllerSocket := "unix:" + filepath.Join(directory, "controller.sock")
	nodeSocket := "unix:" + filepath.Join(directory, "node.sock")

	node := service.NewOvirtCSIDriver(nil, vm.ID())
	node.Mounter = mount.NewFakeMounter(nil)
	node.Devices = devices{}
	go node.Run(nodeSocket)

	parameters := map[string]string{service.ParameterStorageDomainName: domain.Name()}
	driver := service.NewOvirtCSIDriver(client, "")
	service.NewNonBlockingGRPCServer().Start(controllerSocket, driver.IdentityService,
		&controller{ControllerServer: driver.ControllerService, parameters: parameters}, nil)

	config := sanity.NewTestConfig()
	config.Address = nodeSocket
	config.ControllerAddress = controllerSocket
	config.TargetPath = filepath.Join(directory, "target")
	config.StagingPath = filepath.Join(directory, "staging")
	config.TestVolumeParameters = parameters
	// Every request is repeated this many times
	config.IdempotentCount = 3
	sanity.Test(t, config)
}
