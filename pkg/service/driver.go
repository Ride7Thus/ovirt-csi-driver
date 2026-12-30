package service

import (
	ovirtclient "github.com/ovirt/go-ovirt-client/v2"
	"k8s.io/klog"
	"k8s.io/utils/mount"
)

var (
	// VendorVersion - set by ldflags
	VendorVersion = "0.1.1"
	VendorName    = "csi.ovirt.org"
)

type OvirtCSIDriver struct {
	*IdentityService
	*ControllerService
	*NodeService
}

// NewOvirtCSIDriver creates a driver instance. With a node ID it serves the node service,
// which works without the oVirt engine, so ovirtClient is not used and may be nil. Without
// a node ID it serves the controller service.
func NewOvirtCSIDriver(ovirtClient ovirtclient.Client, nodeId ovirtclient.VMID) *OvirtCSIDriver {
	if nodeId != "" {
		klog.Info("Creating driver for node")
		return &OvirtCSIDriver{
			IdentityService: &IdentityService{withoutEngine: true},
			NodeService: &NodeService{
				nodeId:            nodeId,
				MaxVolumesPerNode: DefaultMaxVolumesPerNode,
				Mounter:           mount.New(""),
				Devices:           &linuxDeviceManager{directory: deviceDirectory, sys: sysDirectory},
			},
		}
	}

	d := &OvirtCSIDriver{
		IdentityService: &IdentityService{
			ovirtClient:        ovirtClient,
			TokenRenewalPolicy: ovirtclient.ReconnectPolicy{LifetimePercentage: 90},
		},
	}
	if ovirtClient != nil {
		klog.Info("Creating driver for controller")
		d.ControllerService = &ControllerService{backend: newEngineBackend(ovirtClient)}
	}
	return d
}

// NewOVKSDriver creates a driver instance that serves the controller service and leaves the
// disks to ovirt-k8s-service. It has no account of the oVirt engine.
func NewOVKSDriver(options OVKSOptions) (*OvirtCSIDriver, error) {
	backend, err := newOVKSBackend(options)
	if err != nil {
		return nil, err
	}
	klog.Infof("Creating driver for controller, the disks are made by oVKS at %s", options.URL)
	return &OvirtCSIDriver{
		IdentityService:   &IdentityService{prober: backend},
		ControllerService: &ControllerService{backend: backend},
	}, nil
}

// Run will initiate the grpc services Identity, Controller, and Node.
func (driver *OvirtCSIDriver) Run(endpoint string) {
	// run the gRPC server
	klog.Info("Setting the rpc server")

	s := NewNonBlockingGRPCServer()
	s.Start(endpoint, driver.IdentityService, driver.ControllerService, driver.NodeService)
	s.Wait()
}
