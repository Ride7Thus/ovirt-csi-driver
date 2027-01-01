// Package engine runs csi-sanity against the controller that works with the oVirt engine.
package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/ovirt/csi-driver/pkg/service"
	"github.com/ovirt/csi-driver/test/sanity"
	ovirtclientlog "github.com/ovirt/go-ovirt-client-log/v3"
	ovirtclient "github.com/ovirt/go-ovirt-client/v2"
)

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
	parameters := map[string]string{service.ParameterStorageDomainName: domain.Name()}
	driver := service.NewOvirtCSIDriver(client, "")
	sanity.Run(t, vm.ID(), driver.IdentityService,
		&controller{ControllerServer: driver.ControllerService, parameters: parameters}, parameters)
}
