package diskprofile

import (
	"fmt"
	"testing"

	"github.com/ovirt/csi-driver/pkg/config"
	"github.com/ovirt/csi-driver/pkg/ovirt/rest/storagedomain"
)

func selectorWithDomains(available ...int) *Selector {
	selector := NewSelector()
	selector.listDomains = func(*config.Config, string) ([]*storagedomain.StorageDomain, error) {
		var domains []*storagedomain.StorageDomain
		for i, size := range available {
			domains = append(domains, &storagedomain.StorageDomain{
				Id: fmt.Sprintf("id-%d", i), Name: fmt.Sprintf("domain-%d", i),
				Available: fmt.Sprint(size), ExternalStatus: storagedomain.ExternalStatusOK,
			})
		}
		return domains, nil
	}
	return selector
}

func reserve(t *testing.T, selector *Selector, size int64) (string, func()) {
	t.Helper()
	name, release, err := selector.Reserve(nil, "profile", PolicyLeastUsed, size)
	if err != nil {
		t.Fatal(err)
	}
	return name, release
}

func TestReserveAccountsForDisksBeingCreated(t *testing.T) {
	selector := selectorWithDomains(100, 80)
	var releases []func()
	for i, want := range []string{"domain-0", "domain-1", "domain-0", "domain-1"} {
		// Free space before each selection: 100/80, 70/80, 70/50, 40/50
		name, release := reserve(t, selector, 30)
		if name != want {
			t.Fatalf("disk %d is placed in %s, want %s", i, name, want)
		}
		releases = append(releases, release)
	}
	for _, release := range releases {
		release()
		release() // releasing twice must not free the space of other disks
	}
	if len(selector.reserved) != 0 {
		t.Fatalf("reservations are left: %v", selector.reserved)
	}
	if name, _ := reserve(t, selector, 30); name != "domain-0" {
		t.Fatalf("released space is not used: got %s", name)
	}
}

func TestReserveMoreThanAvailable(t *testing.T) {
	// The engine decides if a thin disk fits, a full domain is still a choice
	selector := selectorWithDomains(10)
	for i := 0; i < 3; i++ {
		if name, _ := reserve(t, selector, 30); name != "domain-0" {
			t.Fatalf("got %s", name)
		}
	}
}

func TestReserveWithoutDomains(t *testing.T) {
	if _, _, err := selectorWithDomains().Reserve(nil, "profile", "", 1); err == nil {
		t.Fatal("selected a storage domain out of none")
	}
}
