package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/utils/mount"
)

const testDiskID = "0a1b2c3d-1111-2222-3333-444455556666"

// fakeDevices finds devices like the real node, but doesn't touch them.
type fakeDevices struct {
	linuxDeviceManager
	filesystem string
	formatted  []string
}

func (d *fakeDevices) GetFilesystem(string) (string, error) { return d.filesystem, nil }

func (d *fakeDevices) MakeFilesystem(_ string, fsType string) error {
	d.formatted = append(d.formatted, fsType)
	d.filesystem = fsType
	return nil
}

type nodeFixture struct {
	*OvirtCSIDriver
	mounter *mount.FakeMounter
	devices *fakeDevices
	device  string
	staging string
	target  string
}

// newNode returns a node without an oVirt client that sees one unformatted disk.
func newNode(t *testing.T) *nodeFixture {
	t.Helper()
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &nodeFixture{
		OvirtCSIDriver: NewOvirtCSIDriver(nil, "vm-id"),
		mounter:        mount.NewFakeMounter(nil),
		devices:        &fakeDevices{linuxDeviceManager: linuxDeviceManager{directory: directory}},
		device:         filepath.Join(directory, "scsi-0QEMU_QEMU_HARDDISK_"+testDiskID),
		staging:        filepath.Join(directory, "staging"),
		target:         filepath.Join(directory, "target"),
	}
	f.Mounter, f.Devices = f.mounter, f.devices
	createFile(t, f.device)
	return f
}

func createFile(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
}

func (f *nodeFixture) mountAt(path string) *mount.MountPoint {
	mounts, _ := f.mounter.List()
	for i := range mounts {
		if mounts[i].Path == path {
			return &mounts[i]
		}
	}
	return nil
}

var testPublishContext = map[string]string{"diskId": testDiskID, "diskInterface": "virtio_scsi"}

func mountCapability(flags ...string) *csi.VolumeCapability {
	return &csi.VolumeCapability{
		AccessType: &csi.VolumeCapability_Mount{Mount: &csi.VolumeCapability_MountVolume{FsType: "xfs", MountFlags: flags}},
		AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
	}
}

func (f *nodeFixture) stageRequest(flags ...string) *csi.NodeStageVolumeRequest {
	return &csi.NodeStageVolumeRequest{
		VolumeId: testDiskID, StagingTargetPath: f.staging,
		PublishContext: testPublishContext, VolumeCapability: mountCapability(flags...),
	}
}

func (f *nodeFixture) publishRequest(flags ...string) *csi.NodePublishVolumeRequest {
	return &csi.NodePublishVolumeRequest{
		VolumeId: testDiskID, StagingTargetPath: f.staging, TargetPath: f.target,
		PublishContext: testPublishContext, VolumeCapability: mountCapability(flags...),
	}
}

func TestFindDevice(t *testing.T) {
	const short = "0a1b2c3d-1111-2222-3"
	const other = "ffffffff-1111-2222-3333-444455556666"
	for _, tc := range []struct {
		name          string
		files         []string
		diskID        string
		diskInterface string
		want          string
		wantCode      codes.Code
	}{
		{name: "full ID", files: []string{"scsi-0QEMU_QEMU_HARDDISK_" + testDiskID}, diskID: testDiskID, diskInterface: "virtio_scsi",
			want: "scsi-0QEMU_QEMU_HARDDISK_" + testDiskID},
		{name: "short ID", files: []string{"scsi-0QEMU_QEMU_HARDDISK_" + short}, diskID: testDiskID, diskInterface: "virtio_scsi",
			want: "scsi-0QEMU_QEMU_HARDDISK_" + short},
		{name: "virtio", files: []string{"virtio-" + short}, diskID: testDiskID, diskInterface: "virtio", want: "virtio-" + short},
		{name: "unknown interface, virtio_scsi", files: []string{"scsi-0QEMU_QEMU_HARDDISK_" + short}, diskID: testDiskID,
			want: "scsi-0QEMU_QEMU_HARDDISK_" + short},
		{name: "unknown interface, virtio", files: []string{"virtio-" + short}, diskID: testDiskID, want: "virtio-" + short},
		{name: "other disk", files: []string{"scsi-0QEMU_QEMU_HARDDISK_" + other}, diskID: testDiskID, wantCode: codes.NotFound},
		{name: "ID shorter than a serial number", diskID: "abc", wantCode: codes.NotFound},
		{name: "unsupported interface", diskID: testDiskID, diskInterface: "ide", wantCode: codes.InvalidArgument},
		{name: "path instead of ID", files: []string{"sda"}, diskID: "x/../sda", wantCode: codes.InvalidArgument},
		{name: "no ID", wantCode: codes.InvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			devices := &linuxDeviceManager{directory: t.TempDir()}
			for _, file := range tc.files {
				createFile(t, filepath.Join(devices.directory, file))
			}
			device, err := devices.FindDevice(tc.diskID, tc.diskInterface)
			if status.Code(err) != tc.wantCode {
				t.Fatalf("got error %v, want code %s", err, tc.wantCode)
			}
			if err == nil && device != filepath.Join(devices.directory, tc.want) {
				t.Fatalf("got device %s, want %s", device, tc.want)
			}
		})
	}
}

// scsiHosts makes a sysfs with a virtio-scsi controller and one of another kind, and returns it with
// the files that start a rescan of them.
func scsiHosts(t *testing.T) (sys string, scan string, other string) {
	t.Helper()
	sys = t.TempDir()
	scans := map[string]string{}
	for host, driver := range map[string]string{"host0": "virtio_scsi", "host1": "iscsi_tcp"} {
		directory := filepath.Join(sys, "class/scsi_host", host)
		if err := os.MkdirAll(directory, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, "proc_name"), []byte(driver+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		scans[driver] = filepath.Join(directory, "scan")
		createFile(t, scans[driver])
	}
	return sys, scans["virtio_scsi"], scans["iscsi_tcp"]
}

func written(path string) string {
	content, _ := os.ReadFile(path)
	return string(content)
}

// The guest may miss the event of a new disk. The disk appears after a rescan.
func TestFindDeviceRescans(t *testing.T) {
	sys, scan, other := scsiHosts(t)
	devices := &linuxDeviceManager{directory: t.TempDir(), sys: sys}
	want := filepath.Join(devices.directory, "scsi-0QEMU_QEMU_HARDDISK_"+testDiskID)
	go func() {
		for written(scan) == "" {
			time.Sleep(time.Millisecond)
		}
		_ = os.WriteFile(want, nil, 0600)
	}()
	got, err := devices.FindDevice(testDiskID, "virtio_scsi")
	if err != nil || got != want {
		t.Fatalf("got %q, %v, want %q", got, err, want)
	}
	if written(scan) != "0 0 -" || written(other) != "" {
		t.Fatalf("unexpected rescans: %q, %q", written(scan), written(other))
	}

	// A disk that is there needs none
	if err := os.Truncate(scan, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := devices.FindDevice(testDiskID, "virtio_scsi"); err != nil || written(scan) != "" {
		t.Fatalf("rescanned for a known disk: %v", err)
	}
}

func TestRescanDevice(t *testing.T) {
	sys := t.TempDir()
	devices := &linuxDeviceManager{directory: t.TempDir(), sys: sys}
	for _, name := range []string{"sda", "vda"} {
		createFile(t, filepath.Join(devices.directory, name))
		if err := os.MkdirAll(filepath.Join(sys, "class/block", name, "device"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	rescan := filepath.Join(sys, "class/block/sda/device/rescan")
	createFile(t, rescan)
	// a virtio disk has no such file
	for _, name := range []string{"sda", "vda"} {
		if err := devices.rescanDevice(filepath.Join(devices.directory, name)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if written(rescan) != "1" {
		t.Fatalf("got %q", written(rescan))
	}
}

func TestNodeMountsVolume(t *testing.T) {
	node := newNode(t)
	ctx := context.Background()

	// Every request is repeated, because kubelet does so after a timeout.
	for i := 0; i < 2; i++ {
		if _, err := node.NodeStageVolume(ctx, node.stageRequest("noatime", "discard")); err != nil {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(node.devices.formatted, []string{"xfs"}) {
		t.Fatalf("formatted as %v, want xfs once", node.devices.formatted)
	}
	staged := node.mountAt(node.staging)
	if staged == nil || staged.Device != node.device || staged.Type != "xfs" || !reflect.DeepEqual(staged.Opts, []string{"noatime", "discard"}) {
		t.Fatalf("unexpected staging mount %+v", staged)
	}

	for i := 0; i < 2; i++ {
		if _, err := node.NodePublishVolume(ctx, node.publishRequest("noatime", "discard")); err != nil {
			t.Fatal(err)
		}
	}
	published := node.mountAt(node.target)
	if published == nil || published.Device != node.device || !reflect.DeepEqual(published.Opts, []string{"bind", "noatime", "discard"}) {
		t.Fatalf("unexpected target mount %+v", published)
	}
	if len(node.mounter.MountPoints) != 2 {
		t.Fatalf("repeated requests mounted the volume again: %+v", node.mounter.MountPoints)
	}

	for i := 0; i < 2; i++ {
		if _, err := node.NodeUnpublishVolume(ctx, &csi.NodeUnpublishVolumeRequest{VolumeId: testDiskID, TargetPath: node.target}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(node.target); !os.IsNotExist(err) {
		t.Fatalf("the target path was not removed: %v", err)
	}
	for i := 0; i < 2; i++ {
		if _, err := node.NodeUnstageVolume(ctx, &csi.NodeUnstageVolumeRequest{VolumeId: testDiskID, StagingTargetPath: node.staging}); err != nil {
			t.Fatal(err)
		}
	}
	if len(node.mounter.MountPoints) != 0 {
		t.Fatalf("mounts are left: %+v", node.mounter.MountPoints)
	}
}

// A disk that was detached while it was mounted comes back as another device.
func TestNodeStageReplacesDeadMount(t *testing.T) {
	for _, tc := range []struct {
		name       string
		unmountErr error
	}{
		{name: "unmounted"},
		{name: "cannot be unmounted", unmountErr: errors.New("busy")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := newNode(t)
			node.devices.filesystem = "xfs"
			if err := os.Mkdir(node.staging, 0750); err != nil {
				t.Fatal(err)
			}
			dead := node.device + "-removed"
			if err := node.mounter.Mount(dead, node.staging, "xfs", nil); err != nil {
				t.Fatal(err)
			}
			node.mounter.UnmountFunc = func(string) error { return tc.unmountErr }

			_, err := node.NodeStageVolume(context.Background(), node.stageRequest())
			want := node.device
			if tc.unmountErr != nil {
				want = dead
			}
			if status.Code(err) != codes.OK && tc.unmountErr == nil || err == nil && tc.unmountErr != nil {
				t.Fatalf("got error %v", err)
			}
			if len(node.mounter.MountPoints) != 1 || node.mountAt(node.staging).Device != want {
				t.Fatalf("got mounts %+v, want %s", node.mounter.MountPoints, want)
			}
		})
	}
}

func TestNodeKeepsExistingFilesystem(t *testing.T) {
	node := newNode(t)
	node.devices.filesystem = "xfs"
	if _, err := node.NodeStageVolume(context.Background(), node.stageRequest()); err != nil {
		t.Fatal(err)
	}
	if len(node.devices.formatted) != 0 {
		t.Fatal("a device with a filesystem was formatted")
	}
}

func TestNodePublishReadOnly(t *testing.T) {
	readOnlyMode := mountCapability()
	readOnlyMode.AccessMode.Mode = csi.VolumeCapability_AccessMode_SINGLE_NODE_READER_ONLY
	block := &csi.VolumeCapability{AccessType: &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}}}
	for _, tc := range []struct {
		name       string
		readOnly   bool
		capability *csi.VolumeCapability
		want       []string
	}{
		{name: "writable", capability: mountCapability(), want: []string{"bind"}},
		{name: "read-only", readOnly: true, capability: mountCapability(), want: []string{"bind", "ro"}},
		{name: "read-only with options", readOnly: true, capability: mountCapability("noatime"), want: []string{"bind", "ro", "noatime"}},
		{name: "read-only access mode", capability: readOnlyMode, want: []string{"bind", "ro"}},
		{name: "writable block", capability: block, want: []string{"bind"}},
		{name: "read-only block", readOnly: true, capability: block, want: []string{"bind", "ro"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := newNode(t)
			stage, publish := node.stageRequest(), node.publishRequest()
			stage.VolumeCapability, publish.VolumeCapability = tc.capability, tc.capability
			publish.Readonly = tc.readOnly
			if _, err := node.NodeStageVolume(context.Background(), stage); err != nil {
				t.Fatal(err)
			}
			if _, err := node.NodePublishVolume(context.Background(), publish); err != nil {
				t.Fatal(err)
			}
			if published := node.mountAt(node.target); published == nil || !reflect.DeepEqual(published.Opts, tc.want) {
				t.Fatalf("got mount %+v, want options %v", published, tc.want)
			}
			// Other pods on the node may still write to the volume
			if staged := node.mountAt(node.staging); staged != nil && len(staged.Opts) != len(tc.capability.GetMount().GetMountFlags()) {
				t.Fatalf("unexpected staging options %v", staged.Opts)
			}
		})
	}
}

// Volumes attached and staged by the previous driver version have no publish context
// and nothing mounted at the staging path.
func TestNodeUpgrade(t *testing.T) {
	node := newNode(t)
	node.devices.filesystem = "xfs"
	request := node.publishRequest()
	request.PublishContext = nil
	if _, err := node.NodePublishVolume(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if published := node.mountAt(node.target); published == nil || published.Device != node.device {
		t.Fatalf("unexpected target mount %+v", published)
	}
	if len(node.devices.formatted) != 0 {
		t.Fatal("the volume was formatted")
	}

	// A volume published by the previous version is mounted from the device itself
	old := newNode(t)
	if err := os.Mkdir(old.target, 0750); err != nil {
		t.Fatal(err)
	}
	if err := old.mounter.Mount(old.device, old.target, "xfs", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := old.NodeUnpublishVolume(context.Background(), &csi.NodeUnpublishVolumeRequest{VolumeId: testDiskID, TargetPath: old.target}); err != nil {
		t.Fatal(err)
	}
	if _, err := old.NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{VolumeId: testDiskID, StagingTargetPath: old.staging}); err != nil {
		t.Fatal(err)
	}
	if len(old.mounter.MountPoints) != 0 {
		t.Fatalf("mounts are left: %+v", old.mounter.MountPoints)
	}
}

// failingRemountMounter mounts the volume, but fails to make it read-only.
type failingRemountMounter struct{ *mount.FakeMounter }

func (m *failingRemountMounter) Mount(source string, target string, fsType string, options []string) error {
	if err := m.FakeMounter.Mount(source, target, fsType, options); err != nil {
		return err
	}
	return errors.New("remount failed")
}

func TestNodePublishFailureLeavesNothingMounted(t *testing.T) {
	node := newNode(t)
	if _, err := node.NodeStageVolume(context.Background(), node.stageRequest()); err != nil {
		t.Fatal(err)
	}
	node.Mounter = &failingRemountMounter{node.mounter}
	request := node.publishRequest()
	request.Readonly = true
	if _, err := node.NodePublishVolume(context.Background(), request); status.Code(err) != codes.Internal {
		t.Fatalf("got %v, want %s", err, codes.Internal)
	}
	if published := node.mountAt(node.target); published != nil {
		t.Fatalf("the volume is left mounted: %+v", published)
	}
}

func TestNodeStageWithoutDevice(t *testing.T) {
	node := newNode(t)
	if err := os.Remove(node.device); err != nil {
		t.Fatal(err)
	}
	if _, err := node.NodeStageVolume(context.Background(), node.stageRequest()); status.Code(err) != codes.NotFound {
		t.Fatalf("got %v, want %s", err, codes.NotFound)
	}
}

func TestNodeGetInfo(t *testing.T) {
	node := newNode(t)
	for _, limit := range []int64{DefaultMaxVolumesPerNode, 20, 0} {
		node.MaxVolumesPerNode = limit
		info, err := node.NodeGetInfo(context.Background(), &csi.NodeGetInfoRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if info.NodeId != "vm-id" || info.MaxVolumesPerNode != limit {
			t.Fatalf("unexpected node info %v, want limit %d", info, limit)
		}
	}
	if limit := NewOvirtCSIDriver(nil, "vm-id").MaxVolumesPerNode; limit != DefaultMaxVolumesPerNode {
		t.Fatalf("default limit is %d", limit)
	}
}
