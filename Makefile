# Image URL to use all building/pushing image targets
IMG ?= quay.io/ovirt/csi-driver:latest

BINDIR=bin
#BINDATA=$(BINDIR)/go-bindata
BINDATA=go-bindata

REV=$(shell git describe --long --tags --match='v*' --always --dirty)

# The version the driver reports, the one in pkg/service/driver.go by default
VERSION ?=
LDFLAGS=-X version.Version=$(REV) -X main.version=$(REV)
ifneq ($(VERSION),)
LDFLAGS+=-X github.com/ovirt/csi-driver/pkg/service.VendorVersion=$(VERSION)
endif

all: build

# Run tests
.PHONY: test
test:
	go test ./pkg/... ./cmd/... ./internal/... -coverprofile cover.out

# Run csi-sanity against the driver with a mock oVirt engine and with a fake ovirt-k8s-service
.PHONY: test-sanity
test-sanity:
	cd test/sanity && go test ./...

# Build the binary
.PHONY: build
build: verify
	go build -trimpath=false -o $(BINDIR)/ovirt-csi-driver -ldflags '$(LDFLAGS)' github.com/ovirt/csi-driver/cmd/ovirt-csi-driver

.PHONY: verify
verify: fmt vet

fmt:
	hack/verify-gofmt.sh
vet:
	hack/verify-govet.sh

.PHONY: image
image:
	podman build . -f Dockerfile -t ${IMG}

# Check that an image has everything the driver calls: make test-image IMG=<image> [ENGINE=docker]
ENGINE ?= podman
.PHONY: test-image
test-image:
	hack/test-image.sh $(ENGINE) $(IMG)

.PHONY: vendor
vendor:
	go mod tidy
	go mod vendor
	go mod verify

$(BINDATA):
	go build -o $(BINDATA) ./vendor/github.com/jteeuwen/go-bindata/go-bindata
