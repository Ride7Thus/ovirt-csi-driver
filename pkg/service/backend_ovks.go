package service

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/net/context"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog"
)

const (
	// ovksRequestTimeout limits a request whose caller set no deadline. The service
	// answers at once, but asks the engine first.
	ovksRequestTimeout = 2 * time.Minute
	// ovksMaxAnswer limits how much of an answer is read
	ovksMaxAnswer = 1 << 20

	ovksFirstPause  = 250 * time.Millisecond
	ovksLongestWait = 3 * time.Second
	// ovksReserve is left of the caller's time to tell it that the work goes on
	ovksReserve = 500 * time.Millisecond
)

// OVKSOptions tell how to reach ovirt-k8s-service (oVKS).
type OVKSOptions struct {
	// URL is the address of the volumes of this cluster:
	// https://<host>/ovirt-k8s-service-api/csi/v1/clusters/<cluster id>
	URL string
	// CAFile has the certificates the service is checked with; empty: those of the system
	CAFile string
	// TokenFile has a projected service account token. It is read again for every
	// request, because the kubelet renews it.
	TokenFile string
}

// ovksBackend leaves the disks to oVKS, which makes them in the engine. The cluster needs
// no account of the engine then.
//
// The service never waits: an answer tells how far the work is, and the driver asks again.
type ovksBackend struct {
	url        string
	tokenFile  string
	client     *http.Client
	firstPause time.Duration
}

var _ StorageBackend = &ovksBackend{}

func newOVKSBackend(options OVKSOptions) (*ovksBackend, error) {
	address, err := url.Parse(options.URL)
	if err != nil {
		return nil, fmt.Errorf("invalid address of oVKS: %w", err)
	}
	// A token sent without TLS can be used by whoever sees it
	if address.Scheme != "https" || address.Host == "" {
		return nil, fmt.Errorf("the address of oVKS must be https://<host>/..., got %q", options.URL)
	}
	if address.RawQuery != "" || address.Fragment != "" || address.User != nil {
		return nil, errors.New("the address of oVKS must have no user, query or fragment")
	}
	if options.TokenFile == "" {
		return nil, errors.New("the file with the token for oVKS is not set")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	if options.CAFile != "" {
		certificates, err := os.ReadFile(options.CAFile)
		if err != nil {
			return nil, fmt.Errorf("the CA of oVKS: %w", err)
		}
		transport.TLSClientConfig.RootCAs = x509.NewCertPool()
		if !transport.TLSClientConfig.RootCAs.AppendCertsFromPEM(certificates) {
			return nil, fmt.Errorf("the CA of oVKS: there are no certificates in %s", options.CAFile)
		}
	}
	return &ovksBackend{
		url:       strings.TrimRight(options.URL, "/"),
		tokenFile: options.TokenFile,
		client: &http.Client{
			Transport: transport,
			Timeout:   ovksRequestTimeout,
			// A followed redirect turns a DELETE into a GET, whose answer means something else
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		firstPause: ovksFirstPause,
	}, nil
}

// The statuses of a volume and of an attachment.
const (
	ovksCreating  = "Creating"
	ovksReady     = "Ready"
	ovksExpanding = "Expanding"
	ovksFailed    = "Failed"
	ovksAttaching = "Attaching"
	ovksAttached  = "Attached"
)

type ovksVolume struct {
	ID        string  `json:"id"`
	SizeBytes int64   `json:"size_bytes"`
	Status    string  `json:"status"`
	Error     *string `json:"error"`
}

// volume returns a volume that can be used.
func (v *ovksVolume) volume() (*Volume, error) {
	switch v.Status {
	case ovksReady:
		return &Volume{ID: v.ID, SizeBytes: v.SizeBytes}, nil
	case ovksFailed:
		reason := "oVKS gave no reason"
		if v.Error != nil && *v.Error != "" {
			reason = *v.Error
		}
		return nil, status.Errorf(codes.Internal, "volume %s has failed: %s", v.ID, reason)
	}
	return nil, status.Errorf(codes.Internal, "volume %s has the unknown status %q", v.ID, v.Status)
}

type ovksAttachment struct {
	DiskID        string `json:"disk_id"`
	DiskInterface string `json:"disk_interface"`
	Status        string `json:"status"`
}

// Probe tells whether oVKS answers and accepts the token.
func (b *ovksBackend) Probe(ctx context.Context) error {
	_, err := b.do(ctx, http.MethodGet, "", nil, &struct{}{})
	return err
}

func (b *ovksBackend) CreateVolume(ctx context.Context, spec VolumeSpec) (*Volume, error) {
	klog.Infof("Creating volume %s of %d bytes", spec.Name, spec.SizeBytes)
	request := struct {
		Name       string            `json:"name"`
		SizeBytes  int64             `json:"size_bytes"`
		Parameters map[string]string `json:"parameters,omitempty"`
	}{spec.Name, spec.SizeBytes, spec.Parameters}
	var found ovksVolume
	if _, err := b.do(ctx, http.MethodPost, "/volumes", request, &found); err != nil {
		return nil, err
	}
	// Asking for the volume by its ID rather than repeating the request: that would
	// start a failed creation anew, and the reason would be lost
	ready, err := b.settled(ctx, found)
	if status.Code(err) == codes.NotFound {
		return nil, status.Errorf(codes.Internal, "volume %s was not created, oVKS doesn't have it any more", spec.Name)
	}
	if err != nil {
		return nil, err
	}
	klog.Infof("Volume %s is ready, its ID is %s", spec.Name, ready.ID)
	return ready.volume()
}

// settled waits until nothing is being done with the volume.
func (b *ovksBackend) settled(ctx context.Context, v ovksVolume) (*ovksVolume, error) {
	path, valid := volumePath(v.ID)
	if !valid {
		return nil, status.Errorf(codes.Internal, "oVKS answered with the invalid volume ID %q", v.ID)
	}
	asked := true // v is an answer already
	err := b.repeat(ctx, func() (string, error) {
		if !asked {
			v = ovksVolume{}
			if _, err := b.do(ctx, http.MethodGet, path, nil, &v); err != nil {
				return "", err
			}
		}
		asked = false
		if v.Status == ovksCreating || v.Status == ovksExpanding {
			return fmt.Sprintf("volume %s is still %s", v.ID, v.Status), nil
		}
		return "", nil
	})
	return &v, err
}

func (b *ovksBackend) GetVolume(ctx context.Context, volumeID string) (*Volume, error) {
	path, valid := volumePath(volumeID)
	if !valid {
		return nil, noSuchVolume(volumeID)
	}
	var found ovksVolume
	if _, err := b.do(ctx, http.MethodGet, path, nil, &found); err != nil {
		return nil, err
	}
	if found.Status == ovksCreating || found.Status == ovksExpanding {
		return &Volume{ID: found.ID, SizeBytes: found.SizeBytes}, nil
	}
	return found.volume()
}

func (b *ovksBackend) DeleteVolume(ctx context.Context, volumeID string) error {
	path, valid := volumePath(volumeID)
	if !valid {
		klog.Infof("%q is not an ID of a volume, nothing to delete", volumeID)
		return nil
	}
	klog.Infof("Deleting volume %s", volumeID)
	return b.remove(ctx, path, fmt.Sprintf("volume %s is still being deleted", volumeID))
}

func (b *ovksBackend) AttachVolume(ctx context.Context, volumeID string, nodeID string) (*Attachment, error) {
	path, valid := volumePath(volumeID)
	if !valid {
		return nil, noSuchVolume(volumeID)
	}
	node, err := uuid.Parse(nodeID)
	if err != nil {
		return nil, status.Errorf(codes.NotFound, "there is no node %q", nodeID)
	}
	klog.Infof("Attaching volume %s to node %s", volumeID, node)
	var attachment ovksAttachment
	err = b.repeat(ctx, func() (string, error) {
		attachment = ovksAttachment{}
		if _, err := b.do(ctx, http.MethodPut, path+"/attachments/"+node.String(), nil, &attachment); err != nil {
			return "", err
		}
		switch attachment.Status {
		case ovksAttached:
			return "", nil
		case ovksAttaching:
			return fmt.Sprintf("volume %s is still being attached to node %s", volumeID, node), nil
		}
		return "", status.Errorf(codes.Internal, "the attachment of volume %s has the unknown status %q", volumeID, attachment.Status)
	})
	if err != nil {
		return nil, err
	}
	klog.Infof("Attached volume %s to node %s", volumeID, node)
	return &Attachment{DiskID: attachment.DiskID, DiskInterface: attachment.DiskInterface}, nil
}

func (b *ovksBackend) DetachVolume(ctx context.Context, volumeID string, nodeID string) error {
	path, valid := volumePath(volumeID)
	node, err := uuid.Parse(nodeID)
	if !valid || err != nil {
		klog.Infof("%q is not an ID of a volume or %q of a node, nothing to detach", volumeID, nodeID)
		return nil
	}
	klog.Infof("Detaching volume %s from node %s", volumeID, node)
	return b.remove(ctx, path+"/attachments/"+node.String(),
		fmt.Sprintf("volume %s is still being detached from node %s", volumeID, node))
}

// remove repeats a DELETE until the service has made sure that the object is gone.
// Kubernetes forgets it then, so nothing else counts as success.
func (b *ovksBackend) remove(ctx context.Context, path string, waiting string) error {
	return b.repeat(ctx, func() (string, error) {
		code, err := b.do(ctx, http.MethodDelete, path, nil, nil)
		switch {
		case status.Code(err) == codes.NotFound:
			// What is gone already is a 204 as well. This answer is about something else, and
			// the sidecars might take "not found" for success.
			return "", status.Error(codes.Internal, status.Convert(err).Message())
		case err != nil:
			return "", err
		case code == http.StatusNoContent:
			return "", nil
		case code == http.StatusAccepted:
			return waiting, nil
		}
		return "", status.Errorf(codes.Unavailable, "oVKS: unexpected answer %d to DELETE %s", code, path)
	})
}

func (b *ovksBackend) ExpandVolume(ctx context.Context, volumeID string, sizeBytes int64) (*Volume, error) {
	path, valid := volumePath(volumeID)
	if !valid {
		return nil, noSuchVolume(volumeID)
	}
	klog.Infof("Expanding volume %s to %d bytes", volumeID, sizeBytes)
	request := struct {
		SizeBytes int64 `json:"size_bytes"`
	}{sizeBytes}
	// While the volume is being expanded the service doesn't take another size. So the
	// first request may have waited for an earlier expansion to a smaller size.
	for attempt := 0; attempt < 2; attempt++ {
		var found ovksVolume
		if _, err := b.do(ctx, http.MethodPatch, path, request, &found); err != nil {
			return nil, err
		}
		settled, err := b.settled(ctx, found)
		if err != nil {
			return nil, err
		}
		volume, err := settled.volume()
		if err != nil || volume.SizeBytes >= sizeBytes {
			return volume, err
		}
	}
	return nil, status.Errorf(codes.Internal,
		"volume %s was not expanded to %d bytes, the events of the engine tell why", volumeID, sizeBytes)
}

// repeat takes a step again until there is nothing to wait for. A step tells what it waits
// for, or "". When the time of the caller is nearly up, repeat returns codes.Aborted: the
// sidecars take the operation for unfinished then and ask again.
func (b *ovksBackend) repeat(ctx context.Context, step func() (waiting string, err error)) error {
	for pause := b.firstPause; ; pause = min(pause*3/2, ovksLongestWait) {
		waiting, err := step()
		if err != nil || waiting == "" {
			return err
		}
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < pause+ovksReserve {
			return status.Error(codes.Aborted, waiting)
		}
		select {
		case <-ctx.Done():
			return status.FromContextError(ctx.Err()).Err()
		case <-time.After(pause):
		}
	}
}

// volumePath returns the path of a volume. All IDs the service gives are UUIDs; another one
// is the ID of no volume, and must not get into a path, where ".." would mean another object.
func volumePath(volumeID string) (string, bool) {
	id, err := uuid.Parse(volumeID)
	return "/volumes/" + id.String(), err == nil
}

func noSuchVolume(volumeID string) error {
	return status.Errorf(codes.NotFound, "there is no volume %q", volumeID)
}

// do sends one request and reads the answer into result, unless that is nil. It returns the
// status code of a successful answer.
func (b *ovksBackend) do(ctx context.Context, method string, path string, body interface{}, result interface{}) (int, error) {
	token, err := os.ReadFile(b.tokenFile)
	if err != nil {
		return 0, status.Errorf(codes.Unavailable, "the token for oVKS: %v", err)
	}
	var content io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return 0, status.Errorf(codes.Internal, "encoding the request to oVKS: %v", err)
		}
		content = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, b.url+path, content)
	if err != nil {
		return 0, status.Errorf(codes.Internal, "the request to oVKS: %v", err)
	}
	request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	request.Header.Set("Accept", "application/json")
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := b.client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return 0, status.FromContextError(ctx.Err()).Err()
		}
		return 0, status.Errorf(codes.Unavailable, "oVKS is not available: %v", err)
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(response.Body, ovksMaxAnswer))
	if err != nil {
		return 0, status.Errorf(codes.Unavailable, "reading the answer of oVKS: %v", err)
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return 0, ovksError(method, path, response.StatusCode, answer)
	}
	if result != nil {
		if err := json.Unmarshal(answer, result); err != nil {
			return 0, status.Errorf(codes.Unavailable, "oVKS: the answer to %s %s is not JSON: %v", method, path, err)
		}
	}
	return response.StatusCode, nil
}

// ovksError makes a gRPC status from an answer that is an error.
func ovksError(method string, path string, code int, answer []byte) error {
	var problem struct {
		Detail string `json:"detail"`
		Errors []struct {
			Field   string `json:"field"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(answer, &problem); err != nil || problem.Detail == "" {
		// Not the service but a web server in front of it. Its 404 says nothing about a volume.
		return status.Errorf(codes.Unavailable, "oVKS: unexpected answer %d %s to %s %s", code, http.StatusText(code), method, path)
	}
	message := "oVKS: " + problem.Detail
	for _, e := range problem.Errors {
		if strings.Contains(problem.Detail, e.Message) {
			continue
		}
		message += "; " + strings.TrimPrefix(e.Field+": ", ": ") + e.Message
	}
	return status.Error(ovksCode(code), message)
}

func ovksCode(code int) codes.Code {
	switch code {
	case http.StatusUnauthorized:
		return codes.Unauthenticated
	case http.StatusForbidden:
		return codes.PermissionDenied
	case http.StatusNotFound:
		return codes.NotFound
	case http.StatusConflict:
		return codes.FailedPrecondition
	case http.StatusUnprocessableEntity:
		return codes.InvalidArgument
	case http.StatusInsufficientStorage:
		return codes.ResourceExhausted
	case http.StatusTooManyRequests:
		return codes.Unavailable
	}
	if code >= 500 {
		// Nobody knows how far the request got. The sidecars ask again after "unavailable",
		// but may take another code for the end of the operation.
		return codes.Unavailable
	}
	return codes.Internal
}
