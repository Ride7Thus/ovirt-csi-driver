package service

import (
	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/golang/protobuf/ptypes/wrappers"
	ovirtclient "github.com/ovirt/go-ovirt-client/v2"
	"golang.org/x/net/context"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog"
)

type tokenReconnector interface {
	ReconnectIfDue(...ovirtclient.ReconnectPolicy) (bool, error)
}

// IdentityService of ovirt-csi-driver
type IdentityService struct {
	ovirtClient ovirtclient.Client
	// TokenRenewalPolicy is configured before the driver starts serving probes.
	TokenRenewalPolicy ovirtclient.ReconnectPolicy
	// withoutEngine is set for the node service, which doesn't need the engine to work.
	withoutEngine bool
	// prober is set when the driver reaches the disks through a service other than the engine.
	prober prober
}

// prober checks the connection to the service. codes.Unavailable means that it may be back soon.
type prober interface {
	Probe(ctx context.Context) error
}

// GetPluginInfo returns the vendor name and version - set in build time
func (i *IdentityService) GetPluginInfo(context.Context, *csi.GetPluginInfoRequest) (*csi.GetPluginInfoResponse, error) {
	return &csi.GetPluginInfoResponse{
		Name:          VendorName,
		VendorVersion: VendorVersion,
	}, nil
}

// GetPluginCapabilities declares the plugins capabilities
func (i *IdentityService) GetPluginCapabilities(context.Context, *csi.GetPluginCapabilitiesRequest) (*csi.GetPluginCapabilitiesResponse, error) {
	return &csi.GetPluginCapabilitiesResponse{
		Capabilities: []*csi.PluginCapability{
			{
				Type: &csi.PluginCapability_Service_{
					Service: &csi.PluginCapability_Service{
						Type: csi.PluginCapability_Service_CONTROLLER_SERVICE,
					},
				},
			},
			{
				Type: &csi.PluginCapability_VolumeExpansion_{
					VolumeExpansion: &csi.PluginCapability_VolumeExpansion{
						Type: csi.PluginCapability_VolumeExpansion_ONLINE,
					},
				},
			},
		},
	}, nil
}

// Probe checks the state of the connection to ovirt-engine, or to the service used instead
func (i *IdentityService) Probe(ctx context.Context, _ *csi.ProbeRequest) (*csi.ProbeResponse, error) {
	if i.withoutEngine {
		return &csi.ProbeResponse{Ready: &wrappers.BoolValue{Value: true}}, nil
	}
	if i.prober != nil {
		return i.probeService(ctx)
	}
	if i.ovirtClient == nil {
		return nil, status.Error(codes.FailedPrecondition, "Could not initialize connection to ovirt-engine")
	}

	if reconnector, ok := i.ovirtClient.(tokenReconnector); ok {
		klog.V(4).Infof("Checking oVirt reconnect: interval=%s lifetime-percentage=%d", i.TokenRenewalPolicy.Interval, i.TokenRenewalPolicy.LifetimePercentage)
		if reconnected, err := reconnector.ReconnectIfDue(i.TokenRenewalPolicy); err != nil {
			// Keep serving with the old token if it still works. A failed renewal
			// does not reset its deadline, so the next probe will retry.
			klog.Warning("oVirt scheduled reconnect failed; testing the current token and retrying on the next probe")
		} else if reconnected {
			klog.Info("oVirt reconnected; testing the active connection")
		} else {
			klog.V(4).Info("oVirt reconnect is not due; testing the current connection")
		}
	}
	err := i.ovirtClient.Test()
	if err != nil {
		klog.Errorf("Could not get connection %v", err)
		return nil, status.Error(codes.FailedPrecondition, "Could not get connection to ovirt-engine")
	}
	return &csi.ProbeResponse{Ready: &wrappers.BoolValue{Value: true}}, nil
}

// probeService reports "not ready" while the service doesn't answer: the sidecars wait then.
// They exit on an error, which is for what doesn't go away by itself, like a refused token.
func (i *IdentityService) probeService(ctx context.Context) (*csi.ProbeResponse, error) {
	err := i.prober.Probe(ctx)
	switch status.Code(err) {
	case codes.OK:
		return &csi.ProbeResponse{Ready: &wrappers.BoolValue{Value: true}}, nil
	case codes.Unavailable:
		klog.Warningf("The driver is not ready: %v", err)
		return &csi.ProbeResponse{Ready: &wrappers.BoolValue{Value: false}}, nil
	case codes.Canceled, codes.DeadlineExceeded:
		return nil, err
	}
	klog.Errorf("The driver is not ready: %v", err)
	return nil, status.Error(codes.FailedPrecondition, status.Convert(err).Message())
}
