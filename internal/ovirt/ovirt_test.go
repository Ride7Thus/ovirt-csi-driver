package ovirt

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNewClientReportsInvalidConfiguration(t *testing.T) {
	file := filepath.Join(t.TempDir(), "ovirt-config.yaml")
	content := "ovirt_url: not-a-url\novirt_username: admin@internal\novirt_password: secret\novirt_insecure: true\n"
	if err := os.WriteFile(file, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OVIRT_CONFIG", file)

	client, err := NewClient()
	if err == nil || client != nil {
		t.Fatalf("got client %v and error %v, want an error only", client, err)
	}
}
