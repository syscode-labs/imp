//go:build linux

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	firecracker "github.com/firecracker-microvm/firecracker-go-sdk"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	imp "github.com/syscode-labs/imp/api/v1alpha1"
)

func snapshotFiles(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, file := range []string{"vm.mem", "vm.state"} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestSnapshotLoadRequest(t *testing.T) {
	dir := snapshotFiles(t)
	cfg := firecracker.Config{SocketPath: filepath.Join(dir, "fc.sock"), VsockDevices: []firecracker.VsockDevice{{CID: 3, Path: filepath.Join(dir, "vsock")}}}
	configureSnapshotBoot(&cfg, dir)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	m, err := newFirecrackerMachine(ctx, cfg, exec.Command("unused"))
	if err != nil {
		t.Fatal(err)
	}
	if !m.Handlers.FcInit.Has(firecracker.LoadSnapshotHandlerName) || m.Handlers.FcInit.Has(firecracker.CreateMachineHandlerName) {
		t.Fatal("snapshot paths selected the cold boot handlers")
	}
	// Substitute a Unix HTTP endpoint for the VMM process. Run the SDK's
	// real initialization handlers and inspect every request on the wire.
	listener, err := net.Listen("unix", cfg.SocketPath)
	if err != nil {
		t.Fatal(err)
	}
	type request struct {
		State  string `json:"snapshot_path"`
		Memory string `json:"mem_file_path"`
		Resume bool   `json:"resume_vm"`
	}
	calls := make(chan request, 1)
	server := http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PUT" || r.URL.Path != "/snapshot/load" {
			t.Errorf("unexpected VMM request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var body request
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		select {
		case calls <- body:
		default:
			t.Error("more than one load request")
		}
		w.WriteHeader(http.StatusNoContent)
	})}
	defer server.Close() //nolint:errcheck
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
	}()
	if err := m.Handlers.FcInit.Remove(firecracker.StartVMMHandlerName).Run(ctx, m); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-calls:
		if got.State != cfg.Snapshot.SnapshotPath || got.Memory != cfg.Snapshot.MemFilePath || !got.Resume {
			t.Fatalf("bad restore request: %+v", got)
		}
	default:
		t.Fatal("SDK never requested snapshot load")
	}
	cold, err := newFirecrackerMachine(ctx, firecracker.Config{}, exec.Command("unused"))
	if err != nil {
		t.Fatal(err)
	}
	if cold.Handlers.FcInit.Has(firecracker.LoadSnapshotHandlerName) || !cold.Handlers.FcInit.Has(firecracker.CreateMachineHandlerName) {
		t.Fatal("ordinary boot must keep the cold boot handlers")
	}
}

func TestSnapshotRejectsUnavailableState(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := imp.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []string{"incomplete", "digest only", "different guest", "different namespace", "parent", "missing memory", "empty state", "directory"} {
		t.Run(tc, func(t *testing.T) {
			snap := &imp.ImpVMSnapshot{}
			snap.Namespace, snap.Name = "default", "child"
			snap.Labels = map[string]string{imp.LabelSnapshotParent: "parent"}
			snap.Spec.Storage.Type = "node-local"
			snap.Spec.SourceVMNamespace, snap.Spec.SourceVMName = "default", "original"
			dir := snapshotFiles(t)
			snap.Status.SnapshotPath = dir
			snap.Status.Phase = "Succeeded"
			var err error
			switch tc {
			case "incomplete":
				snap.Status.Phase = "Running"
			case "digest only":
				snap.Spec.Storage.Type = "oci-registry"
				snap.Status.SnapshotPath = ""
			case "different guest":
				snap.Spec.SourceVMName = "other"
			case "different namespace":
				snap.Spec.SourceVMNamespace = "other"
			case "parent":
				snap.Labels = nil
			case "missing memory":
				err = os.Remove(filepath.Join(dir, "vm.mem"))
			case "empty state":
				err = os.Truncate(filepath.Join(dir, "vm.state"), 0)
			case "directory":
				err = os.Rename(filepath.Join(dir, "vm.state"), filepath.Join(dir, "saved"))
				if err == nil {
					err = os.Mkdir(filepath.Join(dir, "vm.state"), 0700)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			vm := &imp.ImpVM{}
			vm.Namespace, vm.Name = "default", "original"
			vm.Spec.SnapshotRef = snap.Name
			d := &FirecrackerDriver{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(snap).Build()}
			var cfg firecracker.Config
			if err := d.applySnapshotBoot(t.Context(), vm, &cfg); err == nil || cfg.Snapshot.SnapshotPath != "" {
				t.Fatal("invalid snapshot accepted")
			}
		})
	}
}

func TestResumeRequiresCurrentSuspendImage(t *testing.T) {
	vm := &imp.ImpVM{}
	vm.Status.Phase = imp.VMPhaseResuming
	vm.Spec.SnapshotRef = "old-base"
	d := &FirecrackerDriver{}
	var cfg firecracker.Config
	if err := d.applySnapshotBoot(t.Context(), vm, &cfg); err == nil {
		t.Fatal("resume without current image should fail")
	}
	vm.Status.SuspendSnapshotPath = snapshotFiles(t)
	if err := d.applySnapshotBoot(t.Context(), vm, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Snapshot.SnapshotPath != filepath.Join(vm.Status.SuspendSnapshotPath, "vm.state") || !cfg.Snapshot.ResumeVM {
		t.Fatalf("wrong image: %+v", cfg.Snapshot)
	}
}
