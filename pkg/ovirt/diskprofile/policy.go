// Copyright (c) 2025, Oracle and/or its affiliates.
// Licensed under the Universal Permissive License v 1.0 as shown at https://oss.oracle.com/licenses/upl.

package diskprofile

import (
	"fmt"
	"math"
	"math/rand"
	"strconv"
	"time"

	"github.com/ovirt/csi-driver/pkg/ovirt/rest/storagedomain"
	"k8s.io/klog"
)

const PolicyLeastUsed = "leastUsed"

// Select the best domain using the policy
// The current policy picks the storage domain that is least used (most space).
// reserved is the space, by storage domain ID, that is not available anymore even
// though the engine still reports it as such.
func selectDomainUsingPolicy(domains []*storagedomain.StorageDomain, policy string, reserved map[string]int64) (*storagedomain.StorageDomain, error) {
	switch policy {
	case PolicyLeastUsed:
		return selectLeastUsed(domains, reserved)
	default:
		return selectLeastUsed(domains, reserved)
	}
}

func selectLeastUsed(domains []*storagedomain.StorageDomain, reserved map[string]int64) (*storagedomain.StorageDomain, error) {
	if len(domains) == 0 {
		return nil, fmt.Errorf("no storage domains provided")
	}

	maxsize := int64(math.MinInt64)
	var sameChoices []*storagedomain.StorageDomain

	for _, d := range domains {
		size, err := strconv.ParseInt(d.Available, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("failed to parse disk size '%v' for domain '%v': %w", d.Available, d, err)
		}
		klog.Infof("The available size of storage domain '%s' is '%s', used: '%s', reserved: '%d'", d.Name, d.Available, d.Used, reserved[d.Id])
		size -= reserved[d.Id]
		if size > maxsize {
			maxsize = size
			sameChoices = []*storagedomain.StorageDomain{d}
		} else if size == maxsize {
			sameChoices = append(sameChoices, d)
		}
	}

	if len(sameChoices) == 0 {
		return nil, fmt.Errorf("no valid domain found")
	}
	if len(sameChoices) == 1 {
		return sameChoices[0], nil
	}

	// Randomly pick which storage domain to use when more than one choice exists
	rnd := rand.New(rand.NewSource(time.Now().UnixNano()))
	return sameChoices[rnd.Intn(len(sameChoices))], nil
}
