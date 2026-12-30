package inventory

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/jaypipes/ghw"
	"github.com/jaypipes/ghw/pkg/block"
	ghwutil "github.com/jaypipes/ghw/pkg/util"
	"github.com/openshift/assisted-installer-agent/src/config"
	"github.com/openshift/assisted-installer-agent/src/util"
	"github.com/openshift/assisted-service/models"
	"github.com/openshift/assisted-service/pkg/conversions"
	"github.com/sirupsen/logrus"
	"github.com/thoas/go-funk"
)

const (
	applianceAgentPrefix = "agent"
	byIdLocation         = "/dev/disk/by-id"
	byPathLocation       = "/dev/disk/by-path"
	ibftBasePath         = "/sys/firmware/ibft"
	wwnPrefix            = "wwn-"
)

type disks struct {
	dependencies    util.IDependencies
	inventoryConfig *config.InventoryConfig
}

func newDisks(inventoryConfig *config.InventoryConfig, dependencies util.IDependencies) *disks {
	return &disks{dependencies: dependencies, inventoryConfig: inventoryConfig}
}

func getPureWWN(wwn string, byId string) string {
	if wwn == ghwutil.UNKNOWN {
		prefix := byIdLocation + "/" + wwnPrefix
		withoutPrefix := strings.TrimPrefix(byId, prefix)
		return withoutPrefix
	}
	return wwn
}

func (d *disks) getDisksWWNs() map[string]string {
	filesInfo, err := d.dependencies.ReadDir(byIdLocation)

	if err != nil {
		logrus.Warnf("Cannot get disk/by-id information: %s", err)
		return make(map[string]string)
	}

	matchingFiles := funk.Filter(filesInfo, func(fileInfo os.FileInfo) bool {
		basename := filepath.Base(fileInfo.Name())

		if !strings.HasPrefix(basename, wwnPrefix) && !strings.HasPrefix(basename, "nvme-eui") {
			return false
		}

		return fileInfo.Mode()&os.ModeSymlink != 0
	})

	// Finding the disk path (/dev/sda) from the by-id symlink.
	// For example: wwn-0x6141877064533b0020adf3bc0325d664	-> /dev/sdb
	// "wwn-0x6141877064533b0020adf3bc0325d664" is the disk id and the path is: /dev/sdb
	return funk.Map(matchingFiles, func(fileInfo os.FileInfo) (string, string) {
		diskId := filepath.Join(byIdLocation, fileInfo.Name())
		diskPath, err := d.dependencies.EvalSymlinks(diskId)

		if err != nil {
			logrus.WithError(err).Warnf("Cannot resolve disk path from the disk by-id information (disk id is [%s]) - skipping:", diskId)
			return "", ""
		}

		diskPath, err = d.dependencies.Abs(diskPath)

		if err != nil {
			logrus.WithError(err).Warnf("Cannot resolve disk path from the disk by-id information (disk id is [%s]) - skipping:", diskId)
			return "", ""
		}

		return diskPath, diskId
	}).(map[string]string)
}

func (d *disks) getPath(busPath string, diskName string) string {
	path := filepath.Join("/dev", diskName)
	_, err := d.dependencies.Stat(path)
	if err == nil {
		return path
	}
	path = filepath.Join("/dev/disk/by-path", busPath)
	evaledPath, err := d.dependencies.EvalSymlinks(path)
	if err != nil {
		logrus.WithError(err).Warn("EvalSymlink")
		return ""
	}
	ret, err := d.dependencies.Abs(evaledPath)
	if err != nil {
		logrus.WithError(err).Warn("Abs")
		return ""
	}
	return ret
}

func (d *disks) getByPath(busPath string) string {
	if busPath == ghwutil.UNKNOWN {
		return ""
	}
	path := filepath.Join(byPathLocation, busPath)
	if _, err := d.dependencies.Stat(path); err == nil {
		return path
	}
	return ""
}

// getByPathFromDevice returns all by-path symlinks resolving to devPath.
func (d *disks) getByPathFromDevice(devPath string) []string {
	return d.getByPathsFromDevices([]string{devPath})[devPath]
}

// getByPathsFromDevices scans by-path once for all requested device paths.
func (d *disks) getByPathsFromDevices(devPaths []string) map[string][]string {
	byPaths := make(map[string][]string)
	requested := make(map[string]struct{}, len(devPaths))
	for _, devPath := range devPaths {
		if devPath != "" {
			requested[devPath] = struct{}{}
		}
	}
	if len(requested) == 0 {
		return byPaths
	}

	filesInfo, err := d.dependencies.ReadDir(byPathLocation)
	if err != nil {
		logrus.WithError(err).Warnf("Cannot get %s information", byPathLocation)
		return byPaths
	}

	for _, fileInfo := range filesInfo {
		if fileInfo.Mode()&os.ModeSymlink == 0 {
			continue
		}

		byPath := filepath.Join(byPathLocation, fileInfo.Name())
		resolved, err := d.dependencies.EvalSymlinks(byPath)
		if err != nil {
			logrus.WithError(err).Warnf("Cannot resolve by-path symlink [%s] - skipping", byPath)
			continue
		}

		resolved, err = d.dependencies.Abs(resolved)
		if err != nil {
			continue
		}

		if _, ok := requested[resolved]; ok {
			byPaths[resolved] = append(byPaths[resolved], byPath)
		}
	}

	return byPaths
}

func (d *disks) getHctl(name string) string {
	dir := fmt.Sprintf("/sys/block/%s/device/scsi_device", name)
	files, err := d.dependencies.ReadDir(dir)
	if err != nil || len(files) == 0 {
		return ""
	}
	return files[0].Name()
}

func (d *disks) getBootable(path string) bool {
	if path == "" {
		return false
	}
	stdout, stderr, exitCode := d.dependencies.Execute("file", "-s", path)
	if exitCode != 0 {
		logrus.Warnf("Could not get bootable information for path %s: %s", path, stderr)
		return false
	}
	return strings.Contains(stdout, "DOS/MBR boot sector")
}

func (d *disks) hasUUID(path string) bool {
	if path == "" {
		return false
	}

	// Openshift requires VSphere (and maybe other platforms) VMs to have a UUID for disks
	// Here we add this information to the inventory for the assisted-service verification.
	// Getting device page 83 which contains the device WWID(disk.UUID)
	// please see: https://access.redhat.com/solutions/93943
	stdout, stderr, exitCode := d.dependencies.Execute("sg_inq", "-p", "0x83", path)

	logrus.Debugf("UUID information for path %s: exit code %d, stdout: %s\n, stderr: %s", path, exitCode, stdout, stderr)

	if exitCode != 0 {
		logrus.Infof("hasUUID is false for path %s: exit code %d, stdout: %s\n, stderr: %s", path, exitCode, stdout, stderr)
		return false
	}

	return true
}

func unknownToEmpty(value string) string {
	if value == ghwutil.UNKNOWN {
		return ""
	}
	return value
}

func isDeviceMapper(disk *ghw.Disk) bool {
	return strings.HasPrefix(disk.Name, "dm-")
}

func isISCSIDisk(disk *ghw.Disk) bool {
	return strings.Contains(disk.BusPath, "-iscsi-")
}

func isFCDisk(disk *ghw.Disk) bool {
	return strings.Contains(disk.BusPath, "-fc-") || strings.HasPrefix(disk.BusPath, "fc-")
}

func (d *disks) dmUUIDHasPrefix(disk *ghw.Disk, prefix string) bool {
	if !isDeviceMapper(disk) {
		return false
	}
	path := filepath.Join("/sys", "block", disk.Name, "dm", "uuid")
	b, err := d.dependencies.ReadFile(path)
	if err != nil {
		logrus.WithError(err).Warnf("Failed reading dm uuid %s", path)
		return false
	}
	if strings.HasPrefix(string(b), prefix) {
		return true
	}
	return false
}

func (d *disks) isMultipath(disk *ghw.Disk) bool {
	return d.dmUUIDHasPrefix(disk, "mpath-")
}

func (d *disks) isLVM(disk *ghw.Disk) bool {
	return d.dmUUIDHasPrefix(disk, "LVM-")
}

func isMultipleDevices(disk *ghw.Disk) bool {
	return strings.HasPrefix(disk.Name, "md")
}

// Return true if the specified disk belongs
// to an openshift-appliance node
func (d *disks) isAppliance(disk *ghw.Disk) bool {
	if strings.HasPrefix(disk.Name, "dm-") {
		path := filepath.Join("/sys", "block", disk.Name, "dm", "name")
		dmName, err := d.dependencies.ReadFile(path)
		if err != nil {
			return false
		}
		return strings.HasPrefix(string(dmName), applianceAgentPrefix)
	}

	return false
}

func (d *disks) getApplianceDisks(blockDisks []*block.Disk) []*models.Disk {
	// Fetch appliance virtual device if exists
	result := funk.Find(blockDisks, func(blockDisk *block.Disk) bool {
		return d.isAppliance(blockDisk)
	})
	if result == nil {
		return make([]*models.Disk, 0)
	}
	dmDevice := result.(*block.Disk)

	// Get dm device path
	path := d.getPath(dmDevice.BusPath, dmDevice.Name)

	// Set size to 100GiB to avoid validation
	sizeBytes := conversions.GibToBytes(100)

	// Determine whether any device has UUID (implies that the appliance device has one)
	hasUUID := funk.Any(funk.Filter(blockDisks, func(blockDisk *block.Disk) bool {
		return d.hasUUID(d.getPath(blockDisk.BusPath, blockDisk.Name))
	}))

	// Return a disk with some mock data to skip all validations
	return []*models.Disk{
		{
			ByID:                    d.getDisksWWNs()[path],
			ByPath:                  d.getByPath(dmDevice.BusPath),
			Hctl:                    "",
			Model:                   "",
			Name:                    dmDevice.Name,
			Path:                    path,
			DriveType:               models.DriveTypeSSD,
			Serial:                  "",
			SizeBytes:               sizeBytes,
			Vendor:                  "",
			Wwn:                     "",
			Bootable:                false,
			Removable:               false,
			Smart:                   "",
			IsInstallationMedia:     false,
			InstallationEligibility: models.DiskInstallationEligibility{Eligible: true},
			HasUUID:                 hasUUID,
			Holders:                 "",
		},
	}
}

func (d *disks) getHolders(diskName string) string {
	dir := fmt.Sprintf("/sys/block/%s/holders", diskName)
	files, err := d.dependencies.ReadDir(dir)
	if err != nil {
		logrus.WithError(err).Warnf("Failed listing device holders %s", dir)
		return ""
	}
	if len(files) == 0 {
		return ""
	}
	var holders []string
	for _, file := range files {
		holders = append(holders, file.Name())
	}
	return strings.Join(holders, ",")
}

func (d *disks) isDASD(disk *ghw.Disk) bool {
	return strings.HasPrefix(disk.Name, "dasd")
}

func (d *disks) getDASDType(disk *ghw.Disk) models.DriveType {
	sysBlockPath := filepath.Join("/sys", "block", disk.Name)
	sysDevicesPath, err := d.dependencies.EvalSymlinks(sysBlockPath)
	if err != nil {
		logrus.WithError(err).Errorf("Failed to evaluate symlink for DASD device")
		return models.DriveTypeUnknown
	}
	splitPath := strings.Split(sysDevicesPath, "/")

	disciplinePath := strings.Join(append(splitPath[:len(splitPath)-2], "discipline"), "/")
	data, err := d.dependencies.ReadFile(disciplinePath)
	if err != nil {
		logrus.WithError(err).Errorf("Failed to read discipline for DASD device")
		return models.DriveTypeUnknown
	}
	discipline := strings.TrimSpace(string(data))

	if discipline == "ECKD" {
		esePath := strings.Join(append(splitPath[:len(splitPath)-2], "ese"), "/")
		data, err = d.dependencies.ReadFile(esePath)
		if err != nil {
			logrus.WithError(err).Errorf("Failed to read ESE for DASD device")
			return models.DriveTypeUnknown
		}
		ese := strings.TrimSpace(string(data))

		if ese == "1" {
			return models.DriveTypeECKDESE
		} else {
			return models.DriveTypeECKD
		}
	} else if discipline == "FBA" {
		return models.DriveTypeFBA
	}
	return models.DriveTypeUnknown
}

func (d *disks) isHiddenDevice(disk *ghw.Disk) bool {
	path := filepath.Join("/sys", "block", disk.Name, "hidden")
	b, err := d.dependencies.ReadFile(path)
	if err != nil {
		logrus.WithError(err).Warnf("Failed reading hidden file %s", path)
		return false
	}
	return strings.TrimSpace(string(b)) == "1"
}

// checkEligibility checks if a disk is eligible for installation by testing
// it against a list of predicates. Returns all the reasons the disk
// was found to be not eligible, or an empty slice if it was found to
// be eligible. Also returns whether the disk appears to be an installation
// media or not.
func (d *disks) checkEligibility(disk *ghw.Disk) (notEligibleReasons []string, isInstallationMedia bool) {
	if disk.StorageController == ghw.STORAGE_CONTROLLER_UNKNOWN && !d.isMultipath(disk) && !d.isLVM(disk) && !d.isDASD(disk) && !isMultipleDevices(disk) {
		notEligibleReasons = append(notEligibleReasons, "Disk has unknown storage controller")
	}

	if d.isLVM(disk) {
		notEligibleReasons = append(notEligibleReasons, "Disk is an LVM logical volume")
	}

	if isISCSIDisk(disk) {
		notEligibleReasons = append(notEligibleReasons, d.checkEligibilityISCSIState(disk)...)
		notEligibleReasons = append(notEligibleReasons, d.checkEligibilityISCSIinIBFT(disk)...)
	}

	// Don't check partitions if this is an appliance disk, as those disks should be marked as eligible for installation.
	for _, partition := range disk.Partitions {
		if strings.HasPrefix(partition.Label, applianceAgentPrefix) {
			return notEligibleReasons, false
		}
	}

	// Check disk partitions for type, name, and mount points:
	for _, partition := range disk.Partitions {
		if strings.HasSuffix(partition.MountPoint, "iso") {
			notEligibleReasons = append(
				notEligibleReasons,
				"Disk appears to be an ISO installation media (has partition with "+
					"mountpoint suffix iso)",
			)
			isInstallationMedia = true
		}

		if isInstallationMedia {
			continue
		}

		if partition.MountPoint != "" {
			notEligibleReasons = append(
				notEligibleReasons,
				fmt.Sprintf(
					"Disk has partition '%s' mounted on '%s'",
					partition.Name, partition.MountPoint,
				),
			)
		}
	}

	return notEligibleReasons, isInstallationMedia
}

func (d *disks) shouldReturnDisk(disk *block.Disk) bool {
	return !(d.isHiddenDevice(disk) || // Disk is marked as hidden by sysfs
		(strings.HasPrefix(disk.Name, "dm-") && !(d.isMultipath(disk) || d.isLVM(disk))) || // Device mapper devices, except multipath/LVM
		strings.HasPrefix(disk.Name, "loop") || // Loop devices (see `man loop`)
		strings.HasPrefix(disk.Name, "zram")) // Default name usually assigned to "swap on ZRAM" block devices
}

func (d *disks) getDriveType(disk *block.Disk) models.DriveType {
	diskString := disk.DriveType.String()
	var driveType models.DriveType

	if d.isDASD(disk) {
		driveType = d.getDASDType(disk)
	} else if isISCSIDisk(disk) {
		driveType = models.DriveTypeISCSI
	} else if isFCDisk(disk) {
		driveType = models.DriveTypeFC
	} else if d.isMultipath(disk) {
		driveType = models.DriveTypeMultipath
	} else if d.isLVM(disk) {
		driveType = models.DriveTypeLVM
	} else if isMultipleDevices(disk) {
		driveType = models.DriveTypeRAID
	} else if diskString == ghw.DRIVE_TYPE_FDD.String() {
		driveType = models.DriveTypeFDD
	} else if diskString == ghw.DRIVE_TYPE_HDD.String() {
		driveType = models.DriveTypeHDD
	} else if diskString == ghw.DRIVE_TYPE_ODD.String() {
		driveType = models.DriveTypeODD
	} else if diskString == ghw.DRIVE_TYPE_SSD.String() {
		driveType = models.DriveTypeSSD
	} else {
		driveType = models.DriveTypeUnknown
	}

	return driveType
}

func (d *disks) getDisks() []*models.Disk {
	ret := make([]*models.Disk, 0)
	var blockInfo *ghw.BlockInfo
	var err error
	blockInfo, err = d.dependencies.Block(ghw.WithChroot(d.dependencies.GetGhwChrootRoot()))
	if err != nil {
		logrus.WithError(err).Warnf("While getting disks info")
		return ret
	}

	if len(blockInfo.Disks) == 0 {
		return ret
	}

	ordinaryDisks := false
	if disks := d.getApplianceDisks(blockInfo.Disks); len(disks) != 0 {
		ret = disks
	} else {
		ordinaryDisks = true
		diskPath2diskWWN := d.getDisksWWNs()

		for diskIndex, disk := range blockInfo.Disks {
			var eligibility models.DiskInstallationEligibility
			var isInstallationMedia bool

			// Filter out disks that we don't want to return
			if !d.shouldReturnDisk(disk) {
				continue
			}

			eligibility.NotEligibleReasons, isInstallationMedia = d.checkEligibility(disk)
			eligibility.Eligible = len(eligibility.NotEligibleReasons) == 0

			// Optical disks should also be considered installation media
			isInstallationMedia = isInstallationMedia || (disk.DriveType == ghw.DRIVE_TYPE_ODD)

			if !eligibility.Eligible {
				reasons := strings.Join(eligibility.NotEligibleReasons, ", ")
				logrus.Infof(
					"Disk (name %s drive type %v bus path %s vendor %s model %s partitions %s) was found to be ineligible for installation for the following reasons: %s",
					disk.Name, disk.DriveType.String(), disk.BusPath, disk.Vendor, disk.Model, disk.Partitions, reasons)
			}

			path := d.getPath(disk.BusPath, disk.Name)

			rec := models.Disk{
				ByID:                    diskPath2diskWWN[path],
				ByPath:                  d.getBusPath(blockInfo.Disks, diskIndex, disk.BusPath),
				Hctl:                    d.getHctl(disk.Name),
				Model:                   unknownToEmpty(disk.Model),
				Name:                    disk.Name,
				Path:                    path,
				DriveType:               d.getDriveType(disk),
				Serial:                  unknownToEmpty(disk.SerialNumber),
				SizeBytes:               int64(disk.SizeBytes), //nolint: gosec
				Vendor:                  unknownToEmpty(disk.Vendor),
				Wwn:                     getPureWWN(disk.WWN, diskPath2diskWWN[path]),
				Bootable:                d.getBootable(path),
				Removable:               disk.IsRemovable,
				Smart:                   "", // We no longer collect disk S.M.A.R.T. as it's not used and usually not interesting
				IsInstallationMedia:     isInstallationMedia,
				InstallationEligibility: eligibility,
				HasUUID:                 d.hasUUID(path),
				Holders:                 d.getHolders(disk.Name),
			}

			if rec.DriveType == models.DriveTypeISCSI {
				rec.Iscsi = &models.Iscsi{
					HostIPAddress: d.getISCSIHostIPAddress(rec.Name),
				}
			}

			ret = append(ret, &rec)
		}
	}

	// Single scan of /dev/disk/by-path populates ByPaths and fills ByPath for disks whose
	// ghw bus path was absent or not resolvable via Stat (OCPBUGS-146735).
	allPaths := make([]string, 0, len(ret))
	for _, disk := range ret {
		allPaths = append(allPaths, disk.Path)
	}
	byPathsMap := d.getByPathsFromDevices(allPaths)
	for _, disk := range ret {
		disk.ByPaths = byPathsMap[disk.Path]
		if disk.ByPath == "" && len(disk.ByPaths) > 0 {
			disk.ByPath = disk.ByPaths[0]
		}
	}

	// Compute the disk ID only after by-path aliases have been assigned, so it reflects
	// a ByPath selected via the /dev/disk/by-path scan fallback above. ByID keeps
	// precedence over ByPath, which stays ahead of the raw path. Appliance disks keep
	// an empty ID, as before.
	if ordinaryDisks {
		for _, disk := range ret {
			disk.ID = disk.Path
			if disk.ByID != "" {
				disk.ID = disk.ByID
			} else if disk.ByPath != "" {
				disk.ID = disk.ByPath
			}
		}
	}

	return ret
}

// getBusPath - Support special case where two disk have the same busType.
// We reproduce this case by creating a machine using virt-install with the following command which creates a machine
// with two IDE disks HDD and CDROM and both have the same busType.
// virt-install --name=master-1 --cdrom=$PATH/cluster-discovery.iso --vcpus=2 --ram=16384 --disk=size="$DISKGIB",pool="$POOL" --os-variant=rhel-unknown --network=bridge=virbr0,model=virtio --graphics=none --noautoconsole
func (d *disks) getBusPath(disks []*block.Disk, index int, busPath string) string {
	if busPath != ghwutil.UNKNOWN {
		for i, disk := range disks {
			if i == index || disk.BusPath != busPath {
				continue
			}

			// when two disks share the same bus path, we prefer to pretend they have no bus path at all, to avoid confusing between them
			return ""
		}
	}

	return d.getByPath(busPath)
}

// getISCSIHostIPAddress retuns the IP address in use to connect on the iSCSI volume
func (d *disks) getISCSIHostIPAddress(diskName string) string {
	iSCSIHost, err := d.getISCSIHost(diskName)
	if err != nil {
		logrus.WithError(err).Errorf("Failed to resolve iSCSI host")
		return ""
	}

	// Read IP address
	hostIPAdressFile := filepath.Join("/sys/class/iscsi_host", iSCSIHost, "ipaddress")
	data, err := d.dependencies.ReadFile(hostIPAdressFile)
	if err != nil {
		logrus.WithError(err).Errorf("Failed to read host IP address file for iSCSI device")
		return ""
	}

	ipAddress := strings.TrimSpace(string(data))
	return ipAddress
}

func GetDisks(inventoryConfig *config.InventoryConfig, dependencies util.IDependencies) []*models.Disk {
	return newDisks(inventoryConfig, dependencies).getDisks()
}

// Check if the state of the iSCSI disk is running
func (d *disks) checkEligibilityISCSIState(disk *ghw.Disk) []string {
	stateFile := filepath.Join("/sys/block", disk.Name, "device/state")
	state, err := d.dependencies.ReadFile(stateFile)
	if err != nil {
		logrus.WithError(err).Errorf("Failed to read state of iSCSI disk")
		return []string{"Failed to read state of iSCSI disk"}
	}

	if strings.TrimSpace(string(state)) != "running" {
		return []string{"iSCSI disk is not in running state"}
	}

	return []string{}
}

// Check if the target in the iSCSI disk is in iBFT
func (d *disks) checkEligibilityISCSIinIBFT(disk *ghw.Disk) []string {
	iSCSISession, err := d.getISCSISession(disk.Name)
	if err != nil {
		logrus.WithError(err).Errorf("Cannot resolve iSCSI session")
		return []string{"Cannot find iSCSI session"}
	}

	// Read target name
	targetNameFile := filepath.Join("/sys/class/iscsi_session", iSCSISession, "targetname")
	data, err := d.dependencies.ReadFile(targetNameFile)
	if err != nil {
		logrus.WithError(err).Errorf("Failed to read iSCSI target name")
		return []string{"Cannot find iSCSI target name"}
	}
	iSCSITarget := strings.TrimSpace(string(data))

	// Try to find the target used by the iSCSI volume insode the iBFT
	// The iBFT directory structure looks like this:
	// # ls -l
	// total 0
	// drwxr-xr-x. 2 root root 0 Nov  7 10:14 acpi_header
	// drwxr-xr-x. 2 root root 0 Nov  7 10:14 ethernet0
	// drwxr-xr-x. 2 root root 0 Nov  7 10:14 initiator
	// drwxr-xr-x. 2 root root 0 Nov  7 10:14 target0
	//
	// targetN directories contain "target-name" file, which will try to
	// match with the target used by the iSCSI volume on the host.
	files, err := d.dependencies.ReadDir(ibftBasePath)
	if err != nil {
		return []string{"iBFT firmware is missing"}
	}

	for _, file := range files {
		if !file.IsDir() || !strings.Contains(file.Name(), "target") {
			continue
		}

		ibftTargetNameFile := filepath.Join(ibftBasePath, file.Name(), "target-name")
		ibftTargetData, err := d.dependencies.ReadFile(ibftTargetNameFile)
		if err != nil {
			logrus.WithError(err).Warn("Failed to read iSCSI target name in iBFT")
			continue
		}

		if strings.TrimSpace(string(ibftTargetData)) == iSCSITarget {
			return []string{}
		}
	}

	return []string{"iSCSI disk is missing from iBFT"}
}

func (d *disks) getISCSIProperty(diskName string, propertyIndex int) (string, error) {
	// resolve /sys/block/sda ->  /sys/devices/platform/host2/session1/target2:0:0/2:0:0:1/block/sda
	sysBlockPath := filepath.Join("/sys", "block", diskName)
	sysDevicesPath, err := d.dependencies.EvalSymlinks(sysBlockPath)
	if err != nil {
		return "", err
	}

	// extract iSCSI property from the path
	splitPath := strings.Split(sysDevicesPath, "/")
	if len(splitPath) < (propertyIndex + 1) {
		return "", fmt.Errorf("Index %d is above the number of components in path %s", propertyIndex, sysDevicesPath)
	}

	return splitPath[propertyIndex], nil
}

func (d *disks) getISCSIHost(diskName string) (string, error) {
	const hostIndex = 4
	return d.getISCSIProperty(diskName, hostIndex)
}

func (d *disks) getISCSISession(diskName string) (string, error) {
	const sessionIndex = 5
	return d.getISCSIProperty(diskName, sessionIndex)

}
