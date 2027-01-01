// Package ovks runs csi-sanity against the controller that works with ovirt-k8s-service.
package ovks

import (
	"testing"

	"github.com/ovirt/csi-driver/internal/fakeovks"
	"github.com/ovirt/csi-driver/pkg/service"
	"github.com/ovirt/csi-driver/test/sanity"
)

func TestSanity(t *testing.T) {
	const node = "11111111-1111-4111-8111-111111111111"
	server := fakeovks.New(t, node)
	server.Steps = 1
	driver, err := service.NewOVKSDriver(service.OVKSOptions{
		URL: server.URL, CAFile: server.CAFile, TokenFile: server.TokenFile})
	if err != nil {
		t.Fatal(err)
	}
	sanity.Run(t, node, driver.IdentityService, driver.ControllerService, nil)
}
