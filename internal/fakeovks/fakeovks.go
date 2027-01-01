// Package fakeovks is a stand-in for the /csi/v1 API of ovirt-k8s-service in tests. It answers
// like the service, which never waits: whatever is started is done when it is asked again.
package fakeovks

import (
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
)

const (
	base = "/ovirt-k8s-service-api/csi/v1/clusters/"
	mib  = 1 << 20
)

type volume struct {
	id, name, node string
	size, wanted   int64
	// steps are left until what is being done with the volume is finished
	steps     int
	made      bool
	deleting  bool
	detaching bool
	failure   string
}

// Server is the service with one cluster.
type Server struct {
	// URL is the address of the volumes of the cluster
	URL       string
	CAFile    string
	TokenFile string
	// Steps is how many times the driver has to ask until something is finished
	Steps int

	mu       sync.Mutex
	token    string
	nodes    []string
	volumes  map[string]*volume
	failure  string
	snapshot string
	answers  []answer
	requests []string
}

type answer struct {
	code        int
	contentType string
	body        string
}

// New starts the service. It knows the VMs of the cluster by their IDs.
func New(t testing.TB, nodes ...string) *Server {
	t.Helper()
	s := &Server{Steps: 2, nodes: nodes, volumes: map[string]*volume{}}
	server := httptest.NewTLSServer(s)
	t.Cleanup(server.Close)
	directory := t.TempDir()
	s.URL = server.URL + base + uuid.NewString()
	s.CAFile = filepath.Join(directory, "ca.pem")
	s.TokenFile = filepath.Join(directory, "token")
	certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(s.CAFile, certificate, 0600); err != nil {
		t.Fatal(err)
	}
	s.Renew(t)
	return s
}

// Renew replaces the token, as the kubelet does. The old one is refused from now on.
func (s *Server) Renew(t testing.TB) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.token = uuid.NewString()
	if err := os.WriteFile(s.TokenFile, []byte(s.token+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
}

// Answer replaces the answer to the next request that is not answered yet.
func (s *Server) Answer(code int, contentType string, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answers = append(s.answers, answer{code, contentType, body})
}

// FailNext makes the next creation or expansion fail in the engine.
func (s *Server) FailNext(reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failure = reason
}

// Snapshot makes the engine refuse to detach a volume, "" for none.
func (s *Server) Snapshot(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.snapshot = id
}

// Lose deletes the disk of a volume in the engine.
func (s *Server) Lose(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.volumes[id].failure = "The disk of the volume was deleted in the engine"
}

// Expanding starts to make a volume larger, as another request would.
func (s *Server) Expanding(id string, size int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.volumes[id].wanted, s.volumes[id].steps = size, s.Steps
}

// Requests returns the methods and paths of the requests since the last call.
func (s *Server) Requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	requests := s.requests
	s.requests = nil
	return requests
}

// Node returns the VM a volume is attached to, or "".
func (s *Server) Node(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v := s.volumes[id]; v != nil {
		return v.node
	}
	return ""
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, s.path())
	s.requests = append(s.requests, r.Method+" "+path)
	if len(s.answers) > 0 {
		next := s.answers[0]
		s.answers = s.answers[1:]
		w.Header().Set("Content-Type", next.contentType)
		w.Header().Set("Location", s.URL)
		w.WriteHeader(next.code)
		_, _ = w.Write([]byte(next.body))
		return
	}
	// As with the wrong cluster, whose key the token was not signed with
	if r.Header.Get("Authorization") != "Bearer "+s.token || path == r.URL.Path {
		problem(w, http.StatusUnauthorized, "Not signed in: the token is not one of this cluster")
		return
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case path == "" && r.Method == http.MethodGet:
		reply(w, map[string]any{"storage_domains": []string{"data"}})
	case path == "/volumes" && r.Method == http.MethodPost:
		s.create(w, r)
	case len(parts) == 2 && parts[0] == "volumes":
		s.volume(w, r, parts[1])
	case len(parts) == 4 && parts[0] == "volumes" && parts[2] == "attachments":
		s.attachment(w, r, parts[1], parts[3])
	default:
		problem(w, http.StatusNotFound, "Not found")
	}
}

func (s *Server) path() string { return base + s.URL[strings.LastIndex(s.URL, "/")+1:] }

func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name       string            `json:"name"`
		SizeBytes  *int64            `json:"size_bytes"`
		Parameters map[string]string `json:"parameters"`
	}
	if !read(w, r, &body) {
		return
	}
	if body.Name == "" || len(body.Name) > 200 {
		invalid(w, "name", "must have 1 to 200 characters")
		return
	}
	if body.SizeBytes == nil || *body.SizeBytes < 0 || *body.SizeBytes > 1<<50 {
		invalid(w, "size_bytes", "must be 0 to 1125899906842624")
		return
	}
	for name := range body.Parameters {
		known := []string{"storageDomainName", "diskProfileName", "storageDomainSelectionPolicy", "thinProvisioning"}
		if !slices.Contains(known, name) && !strings.EqualFold(name, "fsType") && !strings.HasPrefix(name, "csi.storage.k8s.io/") {
			invalid(w, "parameters."+name, "there is no such parameter")
			return
		}
	}
	for _, v := range s.volumes {
		if v.name != body.Name {
			continue
		}
		if v.deleting {
			problem(w, http.StatusConflict, "The volume with this name is being deleted")
			return
		}
		s.look(w, v)
		return
	}
	v := &volume{id: uuid.NewString(), name: body.Name, size: roundUp(*body.SizeBytes), steps: s.Steps, failure: s.failure}
	s.failure = ""
	s.volumes[v.id] = v
	s.tell(w, v, "Creating")
}

func roundUp(size int64) int64 { return max(1, (size+mib-1)/mib) * mib }

// look answers with a volume, one step later.
func (s *Server) look(w http.ResponseWriter, v *volume) {
	if v.steps > 0 {
		v.steps--
		if v.made {
			s.tell(w, v, "Expanding")
		} else {
			s.tell(w, v, "Creating")
		}
		return
	}
	if v.failure != "" {
		if !v.made {
			// Told once, then there is no such volume
			delete(s.volumes, v.id)
		}
		s.tell(w, v, "Failed")
		return
	}
	v.made = true
	if v.wanted > 0 {
		v.size, v.wanted = v.wanted, 0
	}
	s.tell(w, v, "Ready")
}

func (s *Server) tell(w http.ResponseWriter, v *volume, status string) {
	var reason any
	if status == "Failed" {
		reason = v.failure
	}
	reply(w, map[string]any{"id": v.id, "name": v.name, "size_bytes": v.size, "status": status, "error": reason})
}

func (s *Server) volume(w http.ResponseWriter, r *http.Request, id string) {
	v := s.volumes[id]
	if r.Method == http.MethodDelete {
		switch {
		case v == nil:
			w.WriteHeader(http.StatusNoContent)
		case v.node != "":
			problem(w, http.StatusConflict, "The volume is attached to the VM "+v.node)
		case !v.deleting:
			v.deleting, v.steps = true, s.Steps
			fallthrough
		case v.steps > 0:
			v.steps--
			w.WriteHeader(http.StatusAccepted)
		default:
			delete(s.volumes, id)
			w.WriteHeader(http.StatusNoContent)
		}
		return
	}
	if v == nil || v.deleting {
		problem(w, http.StatusNotFound, "Volume not found")
		return
	}
	if r.Method == http.MethodGet {
		s.look(w, v)
		return
	}
	var body struct {
		SizeBytes int64 `json:"size_bytes"`
	}
	if r.Method != http.MethodPatch {
		problem(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	if !read(w, r, &body) {
		return
	}
	size := roundUp(body.SizeBytes)
	if v.steps == 0 && v.made && v.wanted == 0 && v.failure == "" && v.size < size {
		v.steps = s.Steps
		if s.failure == "" {
			v.wanted = size
		}
		s.failure = ""
		s.tell(w, v, "Expanding")
		return
	}
	s.look(w, v)
}

func (s *Server) attachment(w http.ResponseWriter, r *http.Request, id string, node string) {
	v := s.volumes[id]
	if r.Method == http.MethodDelete {
		switch {
		case v == nil || v.node != node:
			w.WriteHeader(http.StatusNoContent)
		case s.snapshot == id:
			problem(w, http.StatusConflict, "Cannot detach Virtual Disk. The disk is in a snapshot")
		case !v.detaching:
			v.detaching, v.steps = true, s.Steps
			fallthrough
		case v.steps > 0:
			v.steps--
			w.WriteHeader(http.StatusAccepted)
		default:
			v.node, v.detaching = "", false
			w.WriteHeader(http.StatusNoContent)
		}
		return
	}
	switch {
	case r.Method != http.MethodPut:
		problem(w, http.StatusMethodNotAllowed, "Method not allowed")
	case v == nil || v.deleting:
		problem(w, http.StatusNotFound, "Volume not found")
	case !slices.Contains(s.nodes, node):
		problem(w, http.StatusNotFound, "The cluster has no such node")
	case v.node != "" && v.node != node:
		problem(w, http.StatusConflict, "The volume is attached to the VM "+v.node)
	default:
		status := "Attached"
		if v.node == "" {
			v.node, v.steps = node, s.Steps
		}
		if v.steps > 0 {
			v.steps--
			status = "Attaching"
		}
		reply(w, map[string]any{"disk_id": id, "disk_interface": "virtio_scsi", "status": status})
	}
}

// read takes a request the way the service does, which refuses unknown fields.
func read(w http.ResponseWriter, r *http.Request, body any) bool {
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(body); err != nil {
		invalid(w, "", err.Error())
		return false
	}
	return true
}

func reply(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(body); err != nil {
		panic(fmt.Sprintf("encoding an answer: %v", err))
	}
}

func problem(w http.ResponseWriter, code int, detail string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"detail": detail})
}

func invalid(w http.ResponseWriter, field string, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnprocessableEntity)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"detail": strings.TrimPrefix(field+": ", ": ") + message,
		"errors": []map[string]string{{"field": field, "message": message}},
	})
}
