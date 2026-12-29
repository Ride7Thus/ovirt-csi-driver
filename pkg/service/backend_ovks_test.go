package service_test

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/ovirt/csi-driver/internal/fakeovks"
	"github.com/ovirt/csi-driver/pkg/service"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	ovksNode      = "11111111-1111-4111-8111-111111111111"
	ovksOtherNode = "22222222-2222-4222-8222-222222222222"
	ovksNoVolume  = "33333333-3333-4333-8333-333333333333"
	ovksSize      = int64(1 << 30)
)

var ovksCapabilities = []*csi.VolumeCapability{{
	AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
	AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{}},
}}

func newOVKS(t *testing.T) (*fakeovks.Server, *service.OvirtCSIDriver) {
	t.Helper()
	server := fakeovks.New(t, ovksNode, ovksOtherNode)
	driver, err := service.NewOVKSDriver(service.OVKSOptions{URL: server.URL, CAFile: server.CAFile, TokenFile: server.TokenFile})
	if err != nil {
		t.Fatal(err)
	}
	service.SetOVKSPause(driver, time.Millisecond)
	return server, driver
}

func ovksCreate(driver *service.OvirtCSIDriver, name string, size int64) (*csi.CreateVolumeResponse, error) {
	return driver.CreateVolume(context.Background(), &csi.CreateVolumeRequest{
		Name: name, CapacityRange: &csi.CapacityRange{RequiredBytes: size}, VolumeCapabilities: ovksCapabilities,
		Parameters: map[string]string{"fsType": "xfs", "csi.storage.k8s.io/pvc/name": "claim"},
	})
}

func ovksVolume(t *testing.T, driver *service.OvirtCSIDriver) string {
	t.Helper()
	created, err := ovksCreate(driver, "pvc-1", ovksSize)
	if err != nil {
		t.Fatal(err)
	}
	return created.Volume.VolumeId
}

func ovksPublish(driver *service.OvirtCSIDriver, volume string, node string) (*csi.ControllerPublishVolumeResponse, error) {
	return driver.ControllerPublishVolume(context.Background(), &csi.ControllerPublishVolumeRequest{
		VolumeId: volume, NodeId: node, VolumeCapability: ovksCapabilities[0],
	})
}

func ovksUnpublish(driver *service.OvirtCSIDriver, volume string, node string) error {
	_, err := driver.ControllerUnpublishVolume(context.Background(),
		&csi.ControllerUnpublishVolumeRequest{VolumeId: volume, NodeId: node})
	return err
}

func ovksDelete(ctx context.Context, driver *service.OvirtCSIDriver, volume string) error {
	_, err := driver.DeleteVolume(ctx, &csi.DeleteVolumeRequest{VolumeId: volume})
	return err
}

func ovksExpand(driver *service.OvirtCSIDriver, volume string, size int64) (*csi.ControllerExpandVolumeResponse, error) {
	return driver.ControllerExpandVolume(context.Background(), &csi.ControllerExpandVolumeRequest{
		VolumeId: volume, CapacityRange: &csi.CapacityRange{RequiredBytes: size},
	})
}

func wantCode(t *testing.T, err error, code codes.Code, text string) {
	t.Helper()
	if status.Code(err) != code || !strings.Contains(status.Convert(err).Message(), text) {
		t.Fatalf("got %v, want %s with %q", err, code, text)
	}
}

func TestOVKSVolumeLifecycle(t *testing.T) {
	server, driver := newOVKS(t)
	created, err := ovksCreate(driver, "pvc-1", ovksSize)
	if err != nil {
		t.Fatal(err)
	}
	volume := created.Volume.VolumeId
	if created.Volume.CapacityBytes != ovksSize {
		t.Fatalf("unexpected volume %v", created.Volume)
	}
	again, err := ovksCreate(driver, "pvc-1", ovksSize)
	if err != nil || again.Volume.VolumeId != volume {
		t.Fatalf("the repeated request returned %v, %v", again, err)
	}
	_, err = ovksCreate(driver, "pvc-1", 2*ovksSize)
	wantCode(t, err, codes.AlreadyExists, "")

	for i := 0; i < 2; i++ {
		// Kubernetes takes the node ID from the kernel, whose letters may be capital
		published, err := ovksPublish(driver, volume, strings.ToUpper(ovksNode))
		if err != nil {
			t.Fatal(err)
		}
		if published.PublishContext[service.PublishContextDiskID] != volume ||
			published.PublishContext[service.PublishContextDiskInterface] != "virtio_scsi" {
			t.Fatalf("unexpected publish context %v", published.PublishContext)
		}
	}
	_, err = ovksPublish(driver, volume, ovksOtherNode)
	wantCode(t, err, codes.FailedPrecondition, "attached to the VM "+ovksNode)
	wantCode(t, ovksDelete(context.Background(), driver, volume), codes.FailedPrecondition, "attached")

	for i := 0; i < 2; i++ {
		if err := ovksUnpublish(driver, volume, ovksNode); err != nil {
			t.Fatal(err)
		}
		if node := server.Node(volume); node != "" {
			t.Fatalf("the volume was reported as detached, but is attached to %s", node)
		}
	}
	for i := 0; i < 2; i++ {
		if err := ovksDelete(context.Background(), driver, volume); err != nil {
			t.Fatal(err)
		}
	}
	_, err = ovksPublish(driver, volume, ovksNode)
	wantCode(t, err, codes.NotFound, "Volume not found")
	if _, err := ovksCreate(driver, "pvc-1", ovksSize); err != nil {
		t.Fatalf("the name of a deleted volume can't be used again: %v", err)
	}
}

func TestOVKSFailedCreation(t *testing.T) {
	server, driver := newOVKS(t)
	server.FailNext("The engine could not make the disk")
	_, err := ovksCreate(driver, "pvc-1", ovksSize)
	wantCode(t, err, codes.Internal, "The engine could not make the disk")
	if _, err := ovksCreate(driver, "pvc-1", ovksSize); err != nil {
		t.Fatalf("the creation doesn't start anew: %v", err)
	}
	// Another request was told about the failure
	server.Steps = 0
	server.FailNext("The engine could not make the disk")
	server.Requests()
	server.Answer(http.StatusOK, "application/json",
		`{"id":"`+ovksNoVolume+`","name":"pvc-2","size_bytes":1048576,"status":"Creating","error":null}`)
	_, err = ovksCreate(driver, "pvc-2", ovksSize)
	wantCode(t, err, codes.Internal, "was not created")
}

func TestOVKSLostDisk(t *testing.T) {
	server, driver := newOVKS(t)
	volume := ovksVolume(t, driver)
	server.Lose(volume)
	_, err := ovksCreate(driver, "pvc-1", ovksSize)
	wantCode(t, err, codes.Internal, "deleted in the engine")
}

func TestOVKSExpand(t *testing.T) {
	server, driver := newOVKS(t)
	volume := ovksVolume(t, driver)
	// The service rounds up to a MiB; the filesystem has to be expanded all the same
	for i := 0; i < 2; i++ {
		response, err := ovksExpand(driver, volume, 2*ovksSize-1)
		if err != nil {
			t.Fatal(err)
		}
		if response.CapacityBytes != 2*ovksSize || !response.NodeExpansionRequired {
			t.Fatalf("unexpected response %v", response)
		}
	}
	response, err := ovksExpand(driver, volume, ovksSize)
	if err != nil || response.CapacityBytes != 2*ovksSize || response.NodeExpansionRequired {
		t.Fatalf("the volume must stay as it is, got %v, %v", response, err)
	}

	// The service takes no other size while the volume is being expanded
	server.Expanding(volume, 3*ovksSize)
	response, err = ovksExpand(driver, volume, 4*ovksSize)
	if err != nil || response.CapacityBytes != 4*ovksSize {
		t.Fatalf("got %v, %v, want the size of the last request", response, err)
	}

	_, err = ovksExpand(driver, ovksNoVolume, ovksSize)
	wantCode(t, err, codes.NotFound, "")
}

func TestOVKSFailedExpansion(t *testing.T) {
	server, driver := newOVKS(t)
	server.Steps = 0
	volume := ovksVolume(t, driver)
	server.Requests()
	still := `{"id":"` + volume + `","name":"pvc-1","size_bytes":1073741824,"status":"Ready","error":null}`
	server.Answer(http.StatusOK, "application/json", still)
	server.Answer(http.StatusOK, "application/json", still)
	_, err := ovksExpand(driver, volume, 2*ovksSize)
	wantCode(t, err, codes.Internal, "was not expanded")
	if requests := server.Requests(); len(requests) != 2 {
		t.Fatalf("the driver doesn't give up: %v", requests)
	}
}

// TestOVKSUnfinished checks that work in progress is told in time and never taken for finished.
func TestOVKSUnfinished(t *testing.T) {
	server, driver := newOVKS(t)
	volume := ovksVolume(t, driver)
	if _, err := ovksPublish(driver, volume, ovksNode); err != nil {
		t.Fatal(err)
	}
	server.Steps = 1000
	soon := func() context.Context {
		ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
		t.Cleanup(cancel)
		return ctx
	}
	ctx := soon()
	_, err := driver.ControllerUnpublishVolume(ctx, &csi.ControllerUnpublishVolumeRequest{VolumeId: volume, NodeId: ovksNode})
	wantCode(t, err, codes.Aborted, "still being detached")
	if ctx.Err() != nil {
		t.Fatal("the answer came too late for the caller")
	}
	_, err = driver.CreateVolume(soon(), &csi.CreateVolumeRequest{Name: "pvc-2", VolumeCapabilities: ovksCapabilities})
	wantCode(t, err, codes.Aborted, "still Creating")

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	wantCode(t, ovksDelete(cancelled, driver, volume), codes.Canceled, "")
}

func TestOVKSSnapshot(t *testing.T) {
	server, driver := newOVKS(t)
	volume := ovksVolume(t, driver)
	if _, err := ovksPublish(driver, volume, ovksNode); err != nil {
		t.Fatal(err)
	}
	server.Snapshot(volume)
	wantCode(t, ovksUnpublish(driver, volume, ovksNode), codes.FailedPrecondition, "The disk is in a snapshot")
	server.Snapshot("")
	if err := ovksUnpublish(driver, volume, ovksNode); err != nil {
		t.Fatal(err)
	}
}

// TestOVKSInvalidIDs checks that IDs which are none don't get into the path of a request.
func TestOVKSInvalidIDs(t *testing.T) {
	server, driver := newOVKS(t)
	volume := ovksVolume(t, driver)
	server.Requests()
	for _, id := range []string{"..", ".", "a/b", "?", "volume"} {
		if err := ovksDelete(context.Background(), driver, id); err != nil {
			t.Fatal(err)
		}
		if err := ovksUnpublish(driver, volume, id); err != nil {
			t.Fatal(err)
		}
		if err := ovksUnpublish(driver, id, ovksNode); err != nil {
			t.Fatal(err)
		}
		_, err := ovksPublish(driver, volume, id)
		wantCode(t, err, codes.NotFound, "")
		_, err = ovksPublish(driver, id, ovksNode)
		wantCode(t, err, codes.NotFound, "")
		_, err = ovksExpand(driver, id, ovksSize)
		wantCode(t, err, codes.NotFound, "")
	}
	if requests := server.Requests(); len(requests) != 0 {
		t.Fatalf("unexpected requests %v", requests)
	}
}

func TestOVKSErrors(t *testing.T) {
	server, driver := newOVKS(t)
	volume := ovksVolume(t, driver)
	const json, html = "application/json", "text/html"
	create := func() error { _, err := ovksCreate(driver, "pvc-2", ovksSize); return err }
	remove := func() error { return ovksDelete(context.Background(), driver, volume) }
	detach := func() error { return ovksUnpublish(driver, volume, ovksNode) }
	for name, test := range map[string]struct {
		call        func() error
		code        int
		contentType string
		body        string
		want        codes.Code
		text        string
	}{
		"unauthorized":          {create, 401, json, `{"detail":"Not signed in"}`, codes.Unauthenticated, "Not signed in"},
		"forbidden":             {create, 403, json, `{"detail":"no"}`, codes.PermissionDenied, "no"},
		"conflict":              {create, 409, json, `{"detail":"being deleted"}`, codes.FailedPrecondition, "being deleted"},
		"invalid":               {create, 422, json, `{"detail":"Invalid","errors":[{"field":"parameters.x","message":"there is no such parameter"}]}`, codes.InvalidArgument, "Invalid; parameters.x: there is no such parameter"},
		"invalid, told in full": {create, 422, json, `{"detail":"x: is wrong","errors":[{"field":"x","message":"is wrong"}]}`, codes.InvalidArgument, "x: is wrong"},
		"too many":              {create, 429, json, `{"detail":"later"}`, codes.Unavailable, "later"},
		"internal":              {create, 500, json, `{"detail":"oops"}`, codes.Unavailable, "oops"},
		"engine is down":        {create, 502, json, `{"detail":"the engine does not answer"}`, codes.Unavailable, "the engine does not answer"},
		"no space":              {create, 507, json, `{"detail":"Low disk space"}`, codes.ResourceExhausted, "Low disk space"},
		"not JSON":              {create, 200, html, `<html>`, codes.Unavailable, "not JSON"},
		"no volume ID":          {create, 200, json, `{}`, codes.Internal, "invalid volume ID"},
		// Neither says that the volume is gone
		"web server 404":     {remove, 404, html, `<html>`, codes.Unavailable, "404"},
		"service 404":        {remove, 404, json, `{"detail":"Not found"}`, codes.Internal, "Not found"},
		"200 to a DELETE":    {remove, 200, html, `<html>`, codes.Unavailable, "200"},
		"redirect":           {detach, 302, html, ``, codes.Unavailable, "302"},
		"detach, web server": {detach, 503, html, `<html>`, codes.Unavailable, "503"},
	} {
		t.Run(name, func(t *testing.T) {
			server.Answer(test.code, test.contentType, test.body)
			err := test.call()
			wantCode(t, err, test.want, test.text)
			if strings.Count(err.Error(), test.text) != 1 {
				t.Fatalf("the reason is repeated: %v", err)
			}
		})
	}
	if _, err := ovksExpand(driver, volume, ovksSize); err != nil {
		t.Fatalf("the volume is gone: %v", err)
	}
}

func TestOVKSToken(t *testing.T) {
	server, driver := newOVKS(t)
	probe := func() (bool, error) {
		response, err := driver.Probe(context.Background(), &csi.ProbeRequest{})
		return response.GetReady().GetValue(), err
	}
	for i := 0; i < 2; i++ {
		if ready, err := probe(); err != nil || !ready {
			t.Fatalf("the driver is not ready: %v", err)
		}
		server.Renew(t)
	}
	if err := os.WriteFile(server.TokenFile, []byte("another"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := probe()
	wantCode(t, err, codes.FailedPrecondition, "Not signed in")
	if strings.Contains(err.Error(), "another") {
		t.Fatalf("the error has the token: %v", err)
	}
	if err := os.Remove(server.TokenFile); err != nil {
		t.Fatal(err)
	}
	if ready, err := probe(); err != nil || ready {
		t.Fatalf("got %v, %v without a token, want not ready", ready, err)
	}
}

func TestOVKSProbeUnavailable(t *testing.T) {
	server, driver := newOVKS(t)
	server.Answer(http.StatusBadGateway, "application/json", `{"detail":"The service is not connected to the engine"}`)
	for _, want := range []bool{false, true} {
		response, err := driver.Probe(context.Background(), &csi.ProbeRequest{})
		if err != nil || response.GetReady().GetValue() != want {
			t.Fatalf("got %v, %v, want ready %v", response, err, want)
		}
	}
}

func TestOVKSOptions(t *testing.T) {
	server := fakeovks.New(t)
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for name, options := range map[string]service.OVKSOptions{
		"no TLS":       {URL: strings.Replace(server.URL, "https", "http", 1), CAFile: server.CAFile, TokenFile: server.TokenFile},
		"no host":      {URL: "https:///csi/v1", TokenFile: server.TokenFile},
		"query":        {URL: server.URL + "?a=b", TokenFile: server.TokenFile},
		"no token":     {URL: server.URL, CAFile: server.CAFile},
		"no CA file":   {URL: server.URL, CAFile: empty + "-", TokenFile: server.TokenFile},
		"empty CA":     {URL: server.URL, CAFile: empty, TokenFile: server.TokenFile},
		"no URL given": {TokenFile: server.TokenFile},
	} {
		if _, err := service.NewOVKSDriver(options); err == nil {
			t.Errorf("%s: the options were accepted", name)
		}
	}
	// The certificate is checked: without the CA file the test server is unknown
	driver, err := service.NewOVKSDriver(service.OVKSOptions{URL: server.URL + "/", TokenFile: server.TokenFile})
	if err != nil {
		t.Fatal(err)
	}
	response, err := driver.Probe(context.Background(), &csi.ProbeRequest{})
	if err != nil || response.GetReady().GetValue() || len(server.Requests()) != 0 {
		t.Fatalf("got %v, %v from a server with an unknown certificate", response, err)
	}
}
