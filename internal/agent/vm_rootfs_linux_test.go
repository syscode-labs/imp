package agent

import (
	"context"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"

	impdevv1alpha1 "github.com/syscode-labs/imp/api/v1alpha1"
	"github.com/syscode-labs/imp/internal/agent/rootfs"
)

func TestWritableRootfsOwner(t *testing.T) {
	if _, err := exec.LookPath("mke2fs"); err != nil {
		// Only path selection is under test. In minimal Linux test images
		// stand in for mke2fs by creating its output file.
		bin := t.TempDir()
		if err := os.WriteFile(filepath.Join(bin, "mke2fs"), []byte("#!/bin/sh\n: > \"$6\"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	}
	srv := httptest.NewServer(registry.New())
	t.Cleanup(srv.Close)
	image := strings.TrimPrefix(srv.URL, "http://") + "/test/root:latest"
	cfg, err := empty.Image.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Config.Cmd = []string{"/bin/true"}
	img, err := mutate.ConfigFile(empty.Image, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := crane.Push(img, image, crane.Insecure); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"base", "composite"} {
		t.Run(kind, func(t *testing.T) {
			b := &rootfs.Builder{CacheDir: t.TempDir(), Insecure: true}
			d := FirecrackerDriver{Cache: b}
			vm := &impdevv1alpha1.ImpVM{}
			vm.Name = "worker"
			vm.Namespace = "tenant"
			vm.UID = "first"
			vm.Spec.Image = image
			if kind == "composite" {
				vm.Spec.RunnerLayer = image
			}
			ctx := context.Background()
			build := func(vm *impdevv1alpha1.ImpVM) string {
				t.Helper()
				path, err := d.buildRootfs(ctx, vm)
				if err != nil {
					t.Fatal(err)
				}
				return path
			}
			disk := build(vm)
			replacement := vm.DeepCopy()
			replacement.UID = "second"
			other := build(replacement)
			first, err := os.Stat(disk)
			if err != nil {
				t.Fatal(err)
			}
			second, err := os.Stat(other)
			if err != nil {
				t.Fatal(err)
			}
			if os.SameFile(first, second) {
				t.Fatal("two different VM UIDs received the same writable root disk")
			}
			vm.Status.Phase = impdevv1alpha1.VMPhaseSuspending
			if err := d.Stop(ctx, vm); err != nil {
				t.Fatal(err)
			}
			vm.Status.SuspendSnapshotPath = filepath.Join(t.TempDir(), "snapshot")
			if path := build(vm); path != disk {
				t.Fatal("resume did not retain disk")
			}
			if err := os.Remove(disk); err != nil {
				t.Fatal(err)
			}
			if _, err := d.buildRootfs(ctx, vm); err == nil {
				t.Fatal("resume recreated a missing disk")
			}
			if _, err := os.Stat(disk); !os.IsNotExist(err) {
				t.Fatal("missing private disk was reconstructed")
			}
			vm.Status.SuspendSnapshotPath = ""
			vm.Spec.SnapshotRef = "saved"
			if _, err := d.buildRootfs(ctx, vm); err == nil {
				t.Fatal("snapshot boot recreated a missing disk")
			}
			replacement.Status.Phase = impdevv1alpha1.VMPhaseTerminating
			if err := d.Stop(ctx, replacement); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(other); !os.IsNotExist(err) {
				t.Fatal("terminated VM kept its private disk")
			}
		})
	}
}

func TestWritableRootfsSnapshotBinding(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "vm.state")
	if checkSnapshotDisk(state, "disk-a") == nil {
		t.Fatal("accepted legacy unbound snapshot")
	}
	if err := saveSnapshotDisk(state, "disk-a"); err != nil {
		t.Fatal(err)
	}
	if err := checkSnapshotDisk(state, "disk-a"); err != nil {
		t.Fatal(err)
	}
	if checkSnapshotDisk(state, "disk-b") == nil {
		t.Fatal("accepted another VM's snapshot")
	}
	if err := saveSnapshotDisk(state, "disk-b"); err != nil {
		t.Fatal(err)
	}
	if checkSnapshotDisk(state, "disk-a") == nil {
		t.Fatal("retained stale snapshot binding")
	}
}
func TestWritableRootfsNeedsUID(t *testing.T) {
	b := &fakeRootfsBuilder{}
	d := FirecrackerDriver{Cache: b}
	if _, err := d.buildRootfs(t.Context(), &impdevv1alpha1.ImpVM{}); err == nil || b.buildCalled {
		t.Fatal("started building an unowned writable disk")
	}
}

func TestWritableRootfsStaleTermination(t *testing.T) {
	vm := &impdevv1alpha1.ImpVM{}
	vm.Name = "worker"
	vm.UID = "previous"
	vm.Status.Phase = impdevv1alpha1.VMPhaseTerminating
	active := &fcProc{uid: "replacement"}
	d := FirecrackerDriver{procs: map[string]*fcProc{vmKey(vm): active}, Cache: &fakeRootfsBuilder{}}
	if err := d.Stop(t.Context(), vm); err == nil || d.procs[vmKey(vm)] != active {
		t.Fatal("removed a replacement while stopping the previous VM")
	}
	delete(d.procs, vmKey(vm))
	vm.Status.RuntimePID = int64(os.Getpid())
	if err := d.Stop(t.Context(), vm); err == nil {
		t.Fatal("allowed disk removal while the process was alive")
	}
}
