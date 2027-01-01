// A separate module keeps csi-test and its dependencies out of the driver and its vendor directory.
module github.com/ovirt/csi-driver/test/sanity

go 1.25.0

// csi-test v3 is the version for CSI specification 1.2, which the driver implements.
require (
	github.com/container-storage-interface/spec v1.2.0
	github.com/kubernetes-csi/csi-test/v3 v3.1.1
	github.com/ovirt/csi-driver v0.0.0
	github.com/ovirt/go-ovirt-client-log/v3 v3.0.0
	github.com/ovirt/go-ovirt-client/v2 v2.1.0
	k8s.io/utils v0.0.0-20260210185600-b8788abfbbc2
)

require (
	github.com/go-logr/logr v1.4.3 // indirect
	github.com/golang/protobuf v1.5.4 // indirect
	github.com/google/go-cmp v0.7.0 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/hpcloud/tail v1.0.0 // indirect
	github.com/kubernetes-csi/csi-lib-utils v0.7.0 // indirect
	github.com/onsi/ginkgo v1.10.3 // indirect
	github.com/onsi/gomega v1.35.1 // indirect
	github.com/ovirt/go-ovirt v0.0.0-20220427092237-114c47f2835c // indirect
	github.com/pkg/errors v0.9.1 // indirect
	golang.org/x/net v0.56.0 // indirect
	golang.org/x/sys v0.46.0 // indirect
	golang.org/x/text v0.39.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260414002931-afd174a4e478 // indirect
	google.golang.org/grpc v1.82.2 // indirect
	google.golang.org/protobuf v1.36.12-0.20260120151049-f2248ac996af // indirect
	gopkg.in/fsnotify.v1 v1.4.7 // indirect
	gopkg.in/tomb.v1 v1.0.0-20141024135613-dd632973f1e7 // indirect
	gopkg.in/yaml.v2 v2.4.0 // indirect
	gopkg.in/yaml.v3 v3.0.1 // indirect
	k8s.io/apimachinery v0.32.9 // indirect
	k8s.io/klog v1.0.0 // indirect
	k8s.io/klog/v2 v2.140.0 // indirect
	sigs.k8s.io/json v0.0.0-20250730193827-2d320260d730 // indirect
)

replace github.com/ovirt/csi-driver => ../..

// The same revisions as in the go.mod of the driver.
replace (
	github.com/ovirt/go-ovirt => github.com/oracle-cne/go-ovirt v0.0.0-20261110164932-977e9a0f2d54
	github.com/ovirt/go-ovirt-client/v2 => github.com/oracle-cne/go-ovirt-client/v2 v2.1.1-0.20261110171322-7ef47993f10d
)
