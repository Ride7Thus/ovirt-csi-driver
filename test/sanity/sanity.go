// Package sanity runs csi-sanity against the driver. The controller works with a mock
// oVirt engine or with a fake ovirt-k8s-service. The node has no oVirt client at all, and
// its mounts are fake.
package sanity

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/kubernetes-csi/csi-test/v3/pkg/sanity"
	"github.com/ovirt/csi-driver/pkg/service"
	ovirtclient "github.com/ovirt/go-ovirt-client/v2"
	"k8s.io/utils/mount"
)

// devices pretends that every disk is there and formatted.
type devices struct{}

func (devices) FindDevice(diskID string, _ string) (string, error) { return "/dev/" + diskID, nil }
func (devices) GetFilesystem(string) (string, error)               { return "ext4", nil }
func (devices) MakeFilesystem(string, string) error                { return nil }
func (devices) ResizeFilesystem(string, string) error              { return nil }

// Run tests a controller together with the node service of the VM. It can be called once in a
// process: csi-test keeps its tests in a global list, and a second call would repeat those of
// the first one. So every kind of controller has a package of its own.
func Run(t *testing.T, vm ovirtclient.VMID, identity csi.IdentityServer, controller csi.ControllerServer, parameters map[string]string) {
	// Unix socket paths are limited to about 100 characters, t.TempDir() may be longer
	directory, err := os.MkdirTemp("", "csi")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(directory)
	controllerSocket := "unix:" + filepath.Join(directory, "controller.sock")
	nodeSocket := "unix:" + filepath.Join(directory, "node.sock")

	node := service.NewOvirtCSIDriver(nil, vm)
	node.Mounter = mount.NewFakeMounter(nil)
	node.Devices = devices{}
	go node.Run(nodeSocket)
	service.NewNonBlockingGRPCServer().Start(controllerSocket, identity, controller, nil)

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
