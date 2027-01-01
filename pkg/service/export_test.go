package service

import "time"

// SetOVKSPause changes how long the driver waits before it asks oVKS again for the first time.
func SetOVKSPause(driver *OvirtCSIDriver, pause time.Duration) {
	driver.ControllerService.backend.(*ovksBackend).firstPause = pause
}
