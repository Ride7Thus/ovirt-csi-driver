package service

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	ovirtclient "github.com/ovirt/go-ovirt-client/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog"
)

// DeviceManager finds and changes the block devices of the node.
type DeviceManager interface {
	// FindDevice returns the path of the device with this oVirt disk ID. An empty
	// disk interface means that it is not known.
	FindDevice(diskID string, diskInterface string) (string, error)
	// GetFilesystem returns the type of the filesystem on the device, or an empty
	// string if the device is not formatted.
	GetFilesystem(device string) (string, error)
	MakeFilesystem(device string, fsType string) error
	// ResizeFilesystem grows the filesystem mounted at the path to the size of its device.
	// An empty filesystem type means that it is not known.
	ResizeFilesystem(mountPath string, fsType string) error
}

const (
	deviceDirectory = "/dev/disk/by-id"
	sysDirectory    = "/sys"
)

// rescanTimeout is how long udev may take to create the links of the disks that a rescan found.
const rescanTimeout = 5 * time.Second

// serialLength is the length of the disk serial number that udev may cut the disk ID to.
const serialLength = 20

type linuxDeviceManager struct {
	// directory with the links that udev creates for the serial numbers of the disks
	directory string
	// sys is where sysfs is mounted, empty for no rescans
	sys string
}

var _ DeviceManager = &linuxDeviceManager{}

func devicePrefixByInterface(diskInterface string) (string, error) {
	switch ovirtclient.DiskInterface(diskInterface) {
	case ovirtclient.DiskInterfaceVirtIO:
		return "virtio-", nil
	case ovirtclient.DiskInterfaceVirtIOSCSI:
		return "scsi-0QEMU_QEMU_HARDDISK_", nil
	}
	return "", fmt.Errorf("disk interface %q is unsupported", diskInterface)
}

// FindDevice rescans the SCSI bus if there is no such device: the guest may lose the event that tells
// about a new disk, and would never see the disk otherwise.
func (d *linuxDeviceManager) FindDevice(diskID string, diskInterface string) (string, error) {
	device, err := d.lookUpDevice(diskID, diskInterface)
	if status.Code(err) != codes.NotFound || !d.rescanHosts() {
		return device, err
	}
	for end := time.Now().Add(rescanTimeout); ; time.Sleep(100 * time.Millisecond) {
		device, err = d.lookUpDevice(diskID, diskInterface)
		if status.Code(err) != codes.NotFound || time.Now().After(end) {
			return device, err
		}
	}
}

// rescanHosts looks for new disks on the virtio-scsi controllers, and tells whether there are any.
// Other SCSI hosts, such as those of iSCSI sessions, have none of the disks of the driver. oVirt puts
// all disks of a controller on channel 0, target 0. Scanning all targets takes more than ten seconds.
func (d *linuxDeviceManager) rescanHosts() bool {
	if d.sys == "" {
		return false
	}
	names, _ := filepath.Glob(filepath.Join(d.sys, "class/scsi_host/host*/proc_name"))
	rescanned := false
	for _, name := range names {
		driver, err := os.ReadFile(name)
		if err != nil || strings.TrimSpace(string(driver)) != "virtio_scsi" {
			continue
		}
		host := filepath.Dir(name)
		klog.Infof("Rescanning SCSI host %s", host)
		if err := writeAttribute(filepath.Join(host, "scan"), "0 0 -"); err != nil {
			klog.Warningf("Failed to rescan SCSI host %s: %v", host, err)
			continue
		}
		rescanned = true
	}
	return rescanned
}

// rescanDevice makes the kernel read the size of the disk again. The event that tells about a new
// size may be lost like the one about a new disk.
func (d *linuxDeviceManager) rescanDevice(device string) error {
	if d.sys == "" {
		return nil
	}
	path, err := filepath.EvalSymlinks(device)
	if err != nil {
		return err
	}
	err = writeAttribute(filepath.Join(d.sys, "class/block", filepath.Base(path), "device/rescan"), "1")
	if os.IsNotExist(err) {
		// Only SCSI disks can be rescanned
		return nil
	}
	return err
}

// writeAttribute writes to a file of sysfs, where files can't be created.
func writeAttribute(path string, value string) error {
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = file.WriteString(value)
	return errors.Join(err, file.Close())
}

func (d *linuxDeviceManager) lookUpDevice(diskID string, diskInterface string) (string, error) {
	if diskID == "" || strings.ContainsRune(diskID, filepath.Separator) {
		return "", status.Errorf(codes.InvalidArgument, "invalid disk ID %q", diskID)
	}
	interfaces := []string{diskInterface}
	if diskInterface == "" {
		// The controller attaches disks as virtio_scsi, others may have been attached by hand
		interfaces = []string{string(ovirtclient.DiskInterfaceVirtIOSCSI), string(ovirtclient.DiskInterfaceVirtIO)}
	}
	serials := []string{diskID}
	if len(diskID) > serialLength {
		// try with short disk ID, where the serial ID is only 20 chars long (controlled by udev)
		serials = append(serials, diskID[:serialLength])
	}

	for _, name := range interfaces {
		prefix, err := devicePrefixByInterface(name)
		if err != nil {
			return "", status.Error(codes.InvalidArgument, err.Error())
		}
		for _, serial := range serials {
			device := filepath.Join(d.directory, prefix+serial)
			_, err := os.Stat(device)
			if err == nil {
				klog.Infof("Device path %s exists", device)
				return device, nil
			}
			if !os.IsNotExist(err) {
				return "", fmt.Errorf("failed to check device path %s: %w", device, err)
			}
		}
	}
	return "", status.Errorf(codes.NotFound, "device for disk ID %s was not found in %s", diskID, d.directory)
}

func (d *linuxDeviceManager) GetFilesystem(device string) (filesystem string, err error) {
	for i := 0; i < 5; i++ {
		filesystem, err = getDeviceInfo(device)
		if err == nil && filesystem != "" {
			break
		}
		time.Sleep(1 * time.Second)
	}
	return filesystem, err
}

func (d *linuxDeviceManager) MakeFilesystem(device string, fsType string) error {
	return makeFS(device, fsType)
}

func (d *linuxDeviceManager) ResizeFilesystem(mountPath string, fsType string) error {
	device, err := getDeviceByMountPoint(mountPath)
	if err != nil {
		return err
	}
	if err := d.rescanDevice(device); err != nil {
		return status.Errorf(codes.Internal, "failed to read the size of %s again: %v", device, err)
	}
	if fsType == "" {
		if fsType, err = getDeviceInfo(device); err != nil {
			return err
		}
	}

	var cmd *exec.Cmd
	if strings.HasPrefix(fsType, "ext") {
		cmd = exec.Command("resize2fs", device)
	} else if strings.HasPrefix(fsType, "xfs") {
		// Not every version of xfs_growfs accepts a device
		cmd = exec.Command("xfs_growfs", mountPath)
	} else {
		return status.Errorf(codes.InvalidArgument, "fsType %q is neither xfs or ext[234]", fsType)
	}
	klog.Infof("Resizing filesystem %s mounted on %s with %s", fsType, mountPath, cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		return status.Errorf(codes.Internal, "resize failed with %v: %s", err, out)
	}
	klog.Infof("Resized %s filesystem on device %s", fsType, device)
	return nil
}

// getDeviceInfo will return the first Device which is a partition and its filesystem.
// if the given Device disk has no partition then an empty zero valued device will return
func getDeviceInfo(device string) (string, error) {
	devicePath, err := filepath.EvalSymlinks(device)
	if err != nil {
		klog.Errorf("Unable to evaluate symlink for device %s", device)
		return "", errors.New(err.Error())
	}

	// wait for kernel to process events when new device added
	klog.Info("running udevadm settle")
	cmd0 := exec.Command("udevadm", "settle")
	cmd0.Output()

	// Check if device exists.  That is all we use lsblk for, it doesn't return type correctly
	klog.Info("lsblk -nro FSTYPE ", devicePath)
	cmd := exec.Command("lsblk", "-nro", "FSTYPE", devicePath)
	out, err := cmd.Output()
	exitError, incompleteCmd := err.(*exec.ExitError)
	if err != nil && incompleteCmd {
		return "", errors.New(err.Error() + "lsblk failed with " + string(exitError.Stderr))
	}

	// Device exists, now check if it formatted
	klog.Infof("blkid -s TYPE -o value %s", devicePath)
	cmd = exec.Command("blkid", "-s", "TYPE", "-o", "value", devicePath)
	klog.Infof("Running %s", cmd.String())
	out, err = cmd.Output()
	exitError, incompleteCmd = err.(*exec.ExitError)
	if err != nil && exitError.ExitCode() != 0 {
		if exitError.ExitCode() == 2 {
			// device (e.g. /dev/sdb) exists, but it is not formated
			return "", nil
		}
		klog.Infof("blkid failed with %d", exitError.ExitCode())
		return "", errors.New(err.Error() + "blkid failed with " + string(exitError.Stderr))
	}

	reader := bufio.NewReader(bytes.NewReader(out))
	line, _, err := reader.ReadLine()
	if err != nil {
		klog.Errorf("Error occured while trying to read blkid output")
		return "", err
	}
	klog.Infof("blkid returned %s", string(line))

	return string(line), nil
}

func makeFS(device string, fsType string) error {
	// caution, use force flag when creating the filesystem if it doesn't exit.
	klog.Infof("Mounting device %s, with FS %s", device, fsType)

	var cmd *exec.Cmd
	var stdout, stderr bytes.Buffer
	if strings.HasPrefix(fsType, "ext") {
		cmd = exec.Command("mkfs", "-F", "-t", fsType, device)
	} else if strings.HasPrefix(fsType, "xfs") {
		cmd = exec.Command("mkfs", "-t", fsType, "-f", device)
	} else {
		return errors.New(fsType + " is not supported, only xfs and ext are supported")
	}
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	exitError, incompleteCmd := err.(*exec.ExitError)
	if err != nil && incompleteCmd {
		klog.Errorf("stdout: %s", string(stdout.Bytes()))
		klog.Errorf("stderr: %s", string(stderr.Bytes()))
		return errors.New(err.Error() + " mkfs failed with " + exitError.Error())
	}

	return nil
}

func getDeviceByMountPoint(mp string) (string, error) {
	out, err := exec.Command("findmnt", "-nfc", mp).Output()
	if err != nil {
		return "", fmt.Errorf("error: %v\n", err)
	}

	s := strings.Fields(string(out))
	if len(s) < 2 {
		return "", fmt.Errorf("could not parse command output: >%s<", string(out))
	}
	return s[1], nil
}
