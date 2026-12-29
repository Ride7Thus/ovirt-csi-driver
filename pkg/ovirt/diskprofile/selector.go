// Copyright (c) 2025, Oracle and/or its affiliates.
// Licensed under the Universal Permissive License v 1.0 as shown at https://oss.oracle.com/licenses/upl.

package diskprofile

import (
	"fmt"
	"sync"

	"github.com/ovirt/csi-driver/pkg/config"
	"github.com/ovirt/csi-driver/pkg/ovirt/ovclient"
	"github.com/ovirt/csi-driver/pkg/ovirt/rest/disk_profile"
	"github.com/ovirt/csi-driver/pkg/ovirt/rest/storagedomain"
	log "k8s.io/klog"
)

// Selector selects storage domains for new disks and remembers the space promised
// to disks that are still being created. The engine doesn't account for such disks
// in the free space it reports, so without this a burst of requests would put all
// its disks into the same storage domain.
type Selector struct {
	lock sync.Mutex
	// reserved is the space promised to the disks being created, by storage domain ID.
	reserved map[string]int64
	// listDomains returns the storage domains associated with a disk profile.
	listDomains func(config *config.Config, diskProfileName string) ([]*storagedomain.StorageDomain, error)
}

// NewSelector creates a Selector without reservations.
func NewSelector() *Selector {
	return &Selector{
		reserved:    map[string]int64{},
		listDomains: getStorageDomainsFromDiskProfile,
	}
}

// Reserve selects a storage domain from the list of storage domains associated with
// the specified disk profile name and reserves size bytes in it. The caller must call
// release when the disk is allocated or when its creation failed.
func (s *Selector) Reserve(config *config.Config, profileName string, policy string, size int64) (name string, release func(), err error) {
	// The storage domains are listed under the lock on purpose. Otherwise another
	// disk could be allocated and its reservation released after they were listed,
	// and this selection would miss it altogether.
	s.lock.Lock()
	defer s.lock.Unlock()

	domains, err := s.listDomains(config, profileName)
	if err != nil {
		return "", nil, err
	}

	// filter out the domains that cannot be used
	domains, err = getUseableDomains(domains)
	if err != nil {
		return "", nil, err
	}
	if len(domains) == 0 {
		return "", nil, fmt.Errorf("No usable storage domains found for disk profile %s", profileName)
	}

	// pick the best domain given the policy
	domain, err := selectDomainUsingPolicy(domains, policy, s.reserved)
	if err != nil {
		return "", nil, fmt.Errorf("Error selecting domain using policy %s: %s", policy, err.Error())
	}

	log.Infof("Selected storage domain %s for disk profile %s", domain.Name, profileName)
	s.reserved[domain.Id] += size
	var once sync.Once
	return domain.Name, func() { once.Do(func() { s.release(domain.Id, size) }) }, nil
}

func (s *Selector) release(domainID string, size int64) {
	s.lock.Lock()
	defer s.lock.Unlock()
	s.reserved[domainID] -= size
	if s.reserved[domainID] <= 0 {
		delete(s.reserved, domainID)
	}
}

// Get all the storage domains associated with the disk profile name
func getStorageDomainsFromDiskProfile(config *config.Config, diskProfileName string) ([]*storagedomain.StorageDomain, error) {
	ovcli, err := ovclient.GetOVClient(config)
	if err != nil {
		return nil, fmt.Errorf("Error getting ovirt client: %s", err.Error())
	}

	// get the disk profiles by name
	diskProfiles, err := disk_profile.GetDiskProfilesByName(ovcli, diskProfileName)
	if err != nil {
		return nil, fmt.Errorf("Error getting disk profiles by disk profile name %s: %s", diskProfileName, err.Error())
	}

	// get all storage domains
	storageDomainList, err := storagedomain.GetStorageDomains(ovcli)
	if err != nil {
		return nil, fmt.Errorf("Error getting storage domain list: %s", err.Error())
	}

	// create a map of storage domains by storage domain id
	sdMap := make(map[string]*storagedomain.StorageDomain)
	for i, sd := range storageDomainList.StorageDomains {
		sdMap[sd.Id] = &storageDomainList.StorageDomains[i]
	}

	// build a list of storage domains where the domain is being used by a profile
	sdList := []*storagedomain.StorageDomain{}
	for _, dp := range diskProfiles {
		sd, ok := sdMap[dp.StorageDomain.Id]
		if !ok {
			continue
		}
		sdList = append(sdList, sd)
	}

	// return the list of storage domains that can potentially be used
	return sdList, nil
}

// return domains that have external status == ok/info
func getUseableDomains(domains []*storagedomain.StorageDomain) ([]*storagedomain.StorageDomain, error) {
	results := []*storagedomain.StorageDomain{}
	for i, d := range domains {
		if d.ExternalStatus == storagedomain.ExternalStatusOK ||
			d.ExternalStatus == storagedomain.ExternalStatusInfo {
			results = append(results, domains[i])
			log.Infof("Including storage domain %s in selection list", d.Name)
		} else {
			log.Infof("Ignoring storage domain %s. ExternalStatus is %s",
				d.Name, d.ExternalStatus)
		}
	}
	return results, nil
}
