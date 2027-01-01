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
	"github.com/ovirt/csi-driver/internal/fakeovks"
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

// startDriver starts the driver process with a Kubernetes API, but without any configuration of
// oVirt, and connects to it.
func startDriver(t *testing.T, arguments ...string) *grpc.ClientConn {
	t.Helper()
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
	t.Cleanup(kubernetes.Close)

	// Unix socket paths are limited to about 100 characters, t.TempDir() may be longer
	directory, err := os.MkdirTemp("", "csi")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	kubeconfig := filepath.Join(directory, "kubeconfig")
	content := fmt.Sprintf(`{"apiVersion":"v1","kind":"Config","current-context":"test",
"contexts":[{"name":"test","context":{"cluster":"test","user":"test"}}],
"clusters":[{"name":"test","cluster":{"server":%q}}],"users":[{"name":"test","user":{}}]}`, kubernetes.URL)
	if err := os.WriteFile(kubeconfig, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}

	socket := filepath.Join(directory, "csi.sock")
	command := exec.Command(os.Args[0], append([]string{"--endpoint=unix:" + socket, "--livez-port=0"}, arguments...)...)
	command.Env = []string{runMainEnv + "=1", "KUBECONFIG=" + kubeconfig, "HOME=" + directory, "PATH=" + os.Getenv("PATH")}
	var output strings.Builder
	command.Stdout, command.Stderr = &output, &output
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = command.Process.Kill()
		_ = command.Wait()
		if t.Failed() {
			t.Logf("driver output:\n%s", output.String())
		}
	})

	connection, err := grpc.NewClient("unix:"+socket, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { connection.Close() })
	return connection
}

// TestNodeStartsWithoutOvirt starts the driver process the way it runs on a node that has
// no oVirt credentials: only the Kubernetes API is available.
func TestNodeStartsWithoutOvirt(t *testing.T) {
	t.Parallel()
	connection := startDriver(t, "--node-name=worker", "--max-volumes-per-node=20")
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

// TestControllerStartsWithOVKS starts the controller service of a cluster of ovirt-k8s-service,
// which has no oVirt credentials either.
func TestControllerStartsWithOVKS(t *testing.T) {
	t.Parallel()
	server := fakeovks.New(t)
	connection := startDriver(t, "--ovks-url="+server.URL, "--ovks-ca-file="+server.CAFile, "--ovks-token-file="+server.TokenFile)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	probe, err := csi.NewIdentityClient(connection).Probe(ctx, &csi.ProbeRequest{}, grpc.WaitForReady(true))
	if err != nil || !probe.GetReady().GetValue() {
		t.Fatalf("the controller is not ready: %v, %v", probe, err)
	}
	created, err := csi.NewControllerClient(connection).CreateVolume(ctx, &csi.CreateVolumeRequest{
		Name: "pvc-1",
		VolumeCapabilities: []*csi.VolumeCapability{{
			AccessMode: &csi.VolumeCapability_AccessMode{Mode: csi.VolumeCapability_AccessMode_SINGLE_NODE_WRITER},
		}},
	})
	if err != nil || created.GetVolume().GetVolumeId() == "" {
		t.Fatalf("no volume was created: %v, %v", created, err)
	}
}

// TestIncompleteOVKSArguments checks that a forgotten argument doesn't bring back the engine mode.
func TestIncompleteOVKSArguments(t *testing.T) {
	t.Parallel()
	for _, arguments := range [][]string{
		{"--ovks-token-file=token"},
		{"--ovks-ca-file=ca.pem"},
		{"--ovks-url=https://engine.example.com/csi/v1/clusters/id"},
	} {
		command := exec.Command(os.Args[0], arguments...)
		command.Env = []string{runMainEnv + "=1"}
		output, err := command.CombinedOutput()
		if err == nil || !strings.Contains(string(output), "oVKS") && !strings.Contains(string(output), "--ovks-url") {
			t.Errorf("%v: got %v, output:\n%s", arguments, err, output)
		}
	}
}
