package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// runMainEnv makes the test binary behave as the driver itself.
const runMainEnv = "OVIRT_CSI_DRIVER_TEST_RUN_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(runMainEnv) != "" {
		main()
		return
	}
	os.Exit(m.Run())
}

// TestNodeStartsWithoutOvirt starts the driver process the way it runs on a node that has
// no oVirt credentials: only the Kubernetes API is available.
func TestNodeStartsWithoutOvirt(t *testing.T) {
	kubernetes := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const node = `{"kind":"Node","apiVersion":"v1","metadata":{"name":"worker"},"status":{"nodeInfo":{"systemUUID":"vm-id"}}}`
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/nodes":
			fmt.Fprintf(w, `{"kind":"NodeList","apiVersion":"v1","items":[%s]}`, node)
		case "/api/v1/nodes/worker":
			fmt.Fprint(w, node)
		default:
			http.NotFound(w, r)
		}
	}))
	defer kubernetes.Close()

	// Unix socket paths are limited to about 100 characters, t.TempDir() may be longer
	directory, err := os.MkdirTemp("", "csi")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(directory)
	kubeconfig := filepath.Join(directory, "kubeconfig")
	content := fmt.Sprintf(`{"apiVersion":"v1","kind":"Config","current-context":"test",
"contexts":[{"name":"test","context":{"cluster":"test","user":"test"}}],
"clusters":[{"name":"test","cluster":{"server":%q}}],"users":[{"name":"test","user":{}}]}`, kubernetes.URL)
	if err := os.WriteFile(kubeconfig, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}

	socket := filepath.Join(directory, "csi.sock")
	command := exec.Command(os.Args[0],
		"--endpoint=unix:"+socket, "--node-name=worker", "--livez-port=0", "--max-volumes-per-node=20")
	command.Env = []string{runMainEnv + "=1", "KUBECONFIG=" + kubeconfig, "HOME=" + directory, "PATH=" + os.Getenv("PATH")}
	var output strings.Builder
	command.Stdout, command.Stderr = &output, &output
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = command.Process.Kill()
		_ = command.Wait()
		if t.Failed() {
			t.Logf("driver output:\n%s", output.String())
		}
	}()

	connection, err := grpc.NewClient("unix:"+socket, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	probe, err := csi.NewIdentityClient(connection).Probe(ctx, &csi.ProbeRequest{}, grpc.WaitForReady(true))
	if err != nil || !probe.GetReady().GetValue() {
		t.Fatalf("the node is not ready: %v, %v", probe, err)
	}
	info, err := csi.NewNodeClient(connection).NodeGetInfo(ctx, &csi.NodeGetInfoRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if info.NodeId != "vm-id" || info.MaxVolumesPerNode != 20 {
		t.Fatalf("unexpected node info %v", info)
	}
}
