// internal/agent/rootfs/builder_test.go
package rootfs

import (
	"archive/tar"
	"bytes"
	"context"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/stretchr/testify/require"
)

// startRegistry starts an in-memory OCI registry and returns the server + address prefix.
// The address prefix looks like "127.0.0.1:PORT" — prepend to image refs.
func startRegistry(t *testing.T) (srv *httptest.Server, addr string) {
	t.Helper()
	srv = httptest.NewServer(registry.New())
	t.Cleanup(srv.Close)
	addr = strings.TrimPrefix(srv.URL, "http://")
	return srv, addr
}

// makeImage builds a minimal OCI image with the given files and CMD.
// files is a map of path → content (e.g. "/bin/app" → "#!/bin/sh\necho hi").
func makeImage(t *testing.T, cmd []string, files map[string]string) v1.Image {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for name, content := range files {
		name = strings.TrimPrefix(name, "/")
		hdr := &tar.Header{
			Name: name,
			Mode: 0o755,
			Size: int64(len(content)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("tar header: %v", err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatalf("tar write: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}

	layer, err := tarball.LayerFromReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("layer: %v", err)
	}
	img, err := mutate.AppendLayers(empty.Image, layer)
	if err != nil {
		t.Fatalf("append layer: %v", err)
	}
	cf, err := img.ConfigFile()
	if err != nil {
		t.Fatalf("config file: %v", err)
	}
	cf = cf.DeepCopy()
	cf.Config.Cmd = cmd
	img, err = mutate.ConfigFile(img, cf)
	if err != nil {
		t.Fatalf("set config: %v", err)
	}
	return img
}

// pushImage pushes img to the test registry and returns the full image reference.
func pushImage(t *testing.T, addr string, img v1.Image) string {
	t.Helper()
	ref := addr + "/test/img:latest"
	if err := crane.Push(img, ref, crane.Insecure); err != nil {
		t.Fatalf("push: %v", err)
	}
	return ref
}

// hasMke2fs returns true if mke2fs or mkfs.ext4 is available in PATH.
func hasMke2fs() bool {
	_, err1 := exec.LookPath("mke2fs")
	_, err2 := exec.LookPath("mkfs.ext4")
	return err1 == nil || err2 == nil
}

// newBuilder creates a Builder with a temp cache dir, cleaned up after the test.
func newBuilder(t *testing.T) *Builder {
	t.Helper()
	dir := t.TempDir()
	return &Builder{CacheDir: dir, Insecure: true}
}

func TestCachePath(t *testing.T) {
	b := &Builder{CacheDir: "/var/lib/imp/images"}
	got := b.cachePath("abc123")
	want := "/var/lib/imp/images/abc123.ext4"
	if got != want {
		t.Errorf("cachePath = %q, want %q", got, want)
	}
}

func TestBuild_CacheHit(t *testing.T) {
	_, addr := startRegistry(t)
	img := makeImage(t, []string{"/bin/app"}, map[string]string{"/bin/app": "#!/bin/sh"})
	ref := pushImage(t, addr, img)

	b := newBuilder(t)

	// Resolve the image digest to compute the expected cache path.
	pulled, err := b.pullImage(context.Background(), ref)
	if err != nil {
		t.Fatalf("pullImage: %v", err)
	}
	digest, err := pulled.Digest()
	if err != nil {
		t.Fatalf("Digest: %v", err)
	}

	// Pre-populate the cache file so Build() sees a cache hit.
	cachedPath := b.cachePath(digest.Hex)
	if err := os.MkdirAll(b.CacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachedPath, []byte("fake ext4 content"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Build should return the cached path without running mke2fs.
	got, err := b.Build(context.Background(), ref)
	if err != nil {
		t.Fatalf("Build with cache hit: %v", err)
	}
	if got != cachedPath {
		t.Errorf("Build returned %q, want cached path %q", got, cachedPath)
	}
}

func TestPullImage(t *testing.T) {
	_, addr := startRegistry(t)
	img := makeImage(t, []string{"/bin/app"}, map[string]string{"/bin/app": "#!/bin/sh\necho hello"})
	ref := pushImage(t, addr, img)

	b := newBuilder(t)
	pulled, err := b.pullImage(context.Background(), ref)
	if err != nil {
		t.Fatalf("pullImage: %v", err)
	}
	digest, err := pulled.Digest()
	if err != nil {
		t.Fatalf("Digest: %v", err)
	}
	if digest.Hex == "" {
		t.Error("expected non-empty digest hex")
	}
}

func TestExtractLayers(t *testing.T) {
	_, addr := startRegistry(t)
	img := makeImage(t, nil, map[string]string{
		"/etc/hostname": "my-vm\n",
		"/bin/hello":    "#!/bin/sh\necho hello",
	})
	ref := pushImage(t, addr, img)

	b := newBuilder(t)
	pulled, err := b.pullImage(context.Background(), ref)
	if err != nil {
		t.Fatalf("pullImage: %v", err)
	}

	dir := t.TempDir()
	if err := extractLayers(pulled, dir); err != nil {
		t.Fatalf("extractLayers: %v", err)
	}

	// Verify files exist in the extracted directory.
	for _, want := range []string{"etc/hostname", "bin/hello"} {
		path := filepath.Join(dir, want)
		if _, err := os.Stat(path); err != nil {
			t.Errorf("expected %s to exist: %v", want, err)
		}
	}
}

func TestBuildExt4(t *testing.T) {
	if !hasMke2fs() {
		t.Skip("mke2fs/mkfs.ext4 not in PATH — skipping ext4 assembly test")
	}

	// Create a temp dir with a few files to pack into ext4.
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "hello.txt"), []byte("hello from ext4"), 0o644); err != nil {
		t.Fatal(err)
	}

	dest := filepath.Join(t.TempDir(), "test.ext4")
	if err := buildExt4(context.Background(), src, dest, 64); err != nil {
		t.Fatalf("buildExt4: %v", err)
	}

	info, err := os.Stat(dest)
	if err != nil {
		t.Fatalf("stat ext4: %v", err)
	}
	if info.Size() == 0 {
		t.Error("ext4 file is empty")
	}
}

func TestBuild_FullPipeline(t *testing.T) {
	if !hasMke2fs() {
		t.Skip("mke2fs/mkfs.ext4 not in PATH — skipping full pipeline test")
	}

	_, addr := startRegistry(t)
	img := makeImage(t, []string{"/bin/app"}, map[string]string{
		"/bin/app": "#!/bin/sh\necho hello from vm",
	})
	ref := pushImage(t, addr, img)

	b := newBuilder(t)
	path, err := b.Build(context.Background(), ref)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	// Verify the .ext4 file exists in the cache dir.
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("output file not found: %v", err)
	}
	if filepath.Dir(path) != b.CacheDir {
		t.Errorf("output path %q is not inside CacheDir %q", path, b.CacheDir)
	}
	if filepath.Ext(path) != ".ext4" {
		t.Errorf("output path %q should end in .ext4", path)
	}
}

func TestBuild_CacheHitSkipsNetwork(t *testing.T) {
	if !hasMke2fs() {
		t.Skip("mke2fs/mkfs.ext4 not in PATH")
	}

	_, addr := startRegistry(t)
	img := makeImage(t, []string{"/bin/app"}, map[string]string{"/bin/app": "#!/bin/sh"})
	ref := pushImage(t, addr, img)

	b := newBuilder(t)
	path1, err := b.Build(context.Background(), ref)
	if err != nil {
		t.Fatalf("first Build: %v", err)
	}

	// Second call should return the same path (cache hit).
	path2, err := b.Build(context.Background(), ref)
	if err != nil {
		t.Fatalf("second Build: %v", err)
	}
	if path1 != path2 {
		t.Errorf("cache hit returned different path: %q vs %q", path1, path2)
	}
}

func TestBuildComposite_NoExtraLayers(t *testing.T) {
	_, addr := startRegistry(t)
	img := makeImage(t, []string{"/bin/app"}, map[string]string{"/bin/app": "#!/bin/sh"})
	ref := pushImage(t, addr, img)

	b := newBuilder(t)

	// Pre-populate the cache so we don't need mke2fs.
	pulled, err := b.pullImage(context.Background(), ref)
	if err != nil {
		t.Fatalf("pullImage: %v", err)
	}
	digest, err := pulled.Digest()
	if err != nil {
		t.Fatalf("Digest: %v", err)
	}
	cachedPath := b.cachePath(digest.Hex)
	if err := os.MkdirAll(b.CacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachedPath, []byte("fake ext4"), 0o644); err != nil {
		t.Fatal(err)
	}

	// BuildComposite with empty extraLayers should behave like Build (cache hit).
	got, err := b.BuildComposite(context.Background(), ref, nil)
	if err != nil {
		t.Fatalf("BuildComposite(no layers): %v", err)
	}
	if got != cachedPath {
		t.Errorf("got %q, want cached path %q", got, cachedPath)
	}

	// Also test with a slice of empty strings.
	got2, err := b.BuildComposite(context.Background(), ref, []string{"", ""})
	if err != nil {
		t.Fatalf("BuildComposite(empty strings): %v", err)
	}
	if got2 != cachedPath {
		t.Errorf("got %q, want cached path %q", got2, cachedPath)
	}
}

func TestBuildComposite_WithExtraLayer(t *testing.T) {
	_, addr := startRegistry(t)

	// Base image.
	base := makeImage(t, []string{"/bin/app"}, map[string]string{
		"/bin/app": "#!/bin/sh\necho base",
	})
	baseRef := pushImage(t, addr, base)

	// Extra layer image: adds /usr/local/bin/runner.
	extra := makeImage(t, nil, map[string]string{
		"/usr/local/bin/runner": "#!/bin/sh\necho runner",
	})
	extraRef := addr + "/test/extra:latest"
	if err := crane.Push(extra, extraRef, crane.Insecure); err != nil {
		t.Fatalf("push extra: %v", err)
	}

	b := newBuilder(t)

	// Pull both images and build the expected composite digest manually
	// so we can pre-populate the cache without needing mke2fs.
	pulledBase, err := b.pullImage(context.Background(), baseRef)
	if err != nil {
		t.Fatalf("pullImage base: %v", err)
	}
	pulledExtra, err := b.pullImage(context.Background(), extraRef)
	if err != nil {
		t.Fatalf("pullImage extra: %v", err)
	}
	extraLayers, err := pulledExtra.Layers()
	if err != nil {
		t.Fatalf("extra.Layers: %v", err)
	}
	composite, err := mutate.AppendLayers(pulledBase, extraLayers...)
	if err != nil {
		t.Fatalf("AppendLayers: %v", err)
	}
	compositeDigest, err := composite.Digest()
	if err != nil {
		t.Fatalf("composite.Digest: %v", err)
	}
	baseDigest, err := pulledBase.Digest()
	if err != nil {
		t.Fatalf("base.Digest: %v", err)
	}
	extraDigest, err := pulledExtra.Digest()
	if err != nil {
		t.Fatalf("extra.Digest: %v", err)
	}

	// Pre-populate cache for the composite input identity.
	cachedPath := b.cachePath(compositeDigest.Hex + "-" + compositeCacheKey([]string{baseDigest.Hex, extraDigest.Hex}))
	if err := os.MkdirAll(b.CacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachedPath, []byte("fake composite ext4"), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := b.BuildComposite(context.Background(), baseRef, []string{extraRef})
	if err != nil {
		t.Fatalf("BuildComposite: %v", err)
	}
	if got != cachedPath {
		t.Errorf("got %q, want composite cached path %q", got, cachedPath)
	}
}

func TestWriteInit(t *testing.T) {
	tests := []struct {
		name       string
		entrypoint []string
		cmd        []string
		wantInit   bool
		wantScript string
	}{
		{
			name:       "cmd only",
			cmd:        []string{"/bin/app", "--port", "8080"},
			wantInit:   true,
			wantScript: "exec \"/bin/app\" \"--port\" \"8080\"",
		},
		{
			name:       "entrypoint + cmd",
			entrypoint: []string{"/tini", "--"},
			cmd:        []string{"/bin/app"},
			wantInit:   true,
			wantScript: "exec \"/tini\" \"--\" \"/bin/app\"",
		},
		{
			name:     "no cmd or entrypoint",
			wantInit: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			img := makeImage(t, tc.cmd, nil)
			if len(tc.entrypoint) > 0 {
				cf, _ := img.ConfigFile()
				cf = cf.DeepCopy()
				cf.Config.Entrypoint = tc.entrypoint
				img, _ = mutate.ConfigFile(img, cf)
			}

			dir := t.TempDir()
			if err := writeInit(img, dir); err != nil {
				t.Fatalf("writeInit: %v", err)
			}

			initPath := filepath.Join(dir, "sbin", "init")
			_, err := os.Stat(initPath)
			exists := err == nil

			if exists != tc.wantInit {
				t.Errorf("init exists = %v, want %v", exists, tc.wantInit)
			}
			if tc.wantInit {
				content, _ := os.ReadFile(initPath)
				if !strings.Contains(string(content), "[ -f /.imp/env ] && . /.imp/env") {
					t.Fatalf("init script should source /.imp/env, got %q", content)
				}
				if !strings.Contains(string(content), tc.wantScript) {
					t.Errorf("init script = %q, want to contain %q", content, tc.wantScript)
				}
			}
		})
	}
}

func TestWriteInitPreservesLinkedProgram(t *testing.T) {
	for _, kind := range []string{"symlink", "hardlink"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			sbin := filepath.Join(dir, "sbin")
			if kind == "symlink" {
				// Some images also link sbin to usr/sbin.
				require.NoError(t, os.MkdirAll(filepath.Join(dir, "usr", "sbin"), 0o755))
				require.NoError(t, os.Symlink("usr/sbin", sbin))
			} else {
				require.NoError(t, os.Mkdir(sbin, 0o755))
			}
			program := filepath.Join(sbin, "dispatcher")
			require.NoError(t, os.WriteFile(program, []byte("original program"), 0o600))
			initPath := filepath.Join(sbin, "init")
			if kind == "symlink" {
				require.NoError(t, os.Symlink("dispatcher", initPath))
			} else {
				require.NoError(t, os.Link(program, initPath))
			}
			stat := func(path string) os.FileInfo {
				info, err := os.Stat(path)
				require.NoError(t, err)
				return info
			}
			require.NoError(t, writeInit(makeImage(t, nil, nil), dir))
			require.True(t, os.SameFile(stat(initPath), stat(program)), "no command must preserve the original init")

			require.NoError(t, writeInit(makeImage(t, []string{"/bin/app"}, nil), dir))
			data, err := os.ReadFile(program)
			require.NoError(t, err)
			require.Equal(t, "original program", string(data))
			info, err := os.Lstat(initPath)
			require.NoError(t, err)
			require.True(t, info.Mode().IsRegular())
			require.NotZero(t, info.Mode()&0o111)
		})
	}
}

func TestWithEnv(t *testing.T) {
	dir := t.TempDir()
	opt := WithEnv(map[string]string{
		"PORT":     "8080",
		"GREETING": "hello world",
	})
	if err := opt.Apply(dir); err != nil {
		t.Fatalf("WithEnv: %v", err)
	}

	envPath := filepath.Join(dir, ".imp", "env")
	content, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatalf("read env file: %v", err)
	}
	got := string(content)
	if !strings.Contains(got, "export PORT=\"8080\"") {
		t.Fatalf("env file missing PORT export: %q", got)
	}
	if !strings.Contains(got, "export GREETING=\"hello world\"") {
		t.Fatalf("env file missing GREETING export: %q", got)
	}
	if !strings.HasPrefix(opt.CacheKey(), "env-") {
		t.Fatalf("unexpected env cache key: %q", opt.CacheKey())
	}

	opt2 := WithEnv(map[string]string{"PORT": "9090"})
	if opt.CacheKey() == opt2.CacheKey() {
		t.Fatalf("expected different env cache keys, got %q", opt.CacheKey())
	}
}

func TestWithRunnerGuestAgentUsesRunnerInitAndDistinctCacheKey(t *testing.T) {
	tmpDir := t.TempDir()
	agentPath := filepath.Join(tmpDir, "source-agent")
	if err := os.WriteFile(agentPath, []byte("guest-agent"), 0o755); err != nil {
		t.Fatal(err)
	}

	opt := WithRunnerGuestAgent(agentPath)
	if !strings.HasPrefix(opt.CacheKey(), "ga-runner-v2-") {
		t.Fatalf("CacheKey() = %q, want runner version and content digest", opt.CacheKey())
	}
	rootDir := filepath.Join(tmpDir, "root")
	if err := opt.Apply(rootDir); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(rootDir, ".imp", "init"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != runnerInitScript {
		t.Fatalf("runner init = %q, want %q", got, runnerInitScript)
	}
}

func TestRunnerInitCreatesResolverBeforeGuestAgent(t *testing.T) {
	resolver := "ln -sf /proc/net/pnp /etc/resolv.conf\n"
	resolverAt := strings.Index(runnerInitScript, resolver)
	agentAt := strings.Index(runnerInitScript, "exec /.imp/guest-agent\n")
	if resolverAt < 0 {
		t.Fatalf("runner init does not create /etc/resolv.conf: %q", runnerInitScript)
	}
	if agentAt < 0 || resolverAt > agentAt {
		t.Fatalf("resolver setup must precede guest-agent execution: %q", runnerInitScript)
	}
	if !strings.HasPrefix(runnerInitScript, "#!/bin/sh\n"+virtualFilesystemMounts) {
		t.Fatalf("runner init changed existing virtual filesystem mounts: %q", runnerInitScript)
	}
}

func TestWithRunnerGuestAgentCacheKeyChangesWithContent(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "guest-agent-v1")
	second := filepath.Join(dir, "guest-agent-v2")
	if err := os.WriteFile(first, []byte("guest-agent-v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(second, []byte("guest-agent-v2"), 0o755); err != nil {
		t.Fatal(err)
	}

	if got, other := WithRunnerGuestAgent(first).CacheKey(), WithRunnerGuestAgent(second).CacheKey(); got == other {
		t.Fatalf("different guest-agent inputs share cache key %q", got)
	}
}

func TestCompositeCacheKeyChangesWithLayerDigestAndReusesUnchangedInputs(t *testing.T) {
	first := compositeCacheKey([]string{"base", "runner-v1"})
	second := compositeCacheKey([]string{"base", "runner-v2"})
	if first == second {
		t.Fatalf("different runner layer inputs share cache key %q", first)
	}
	if got := compositeCacheKey([]string{"base", "runner-v1"}); got != first {
		t.Fatalf("unchanged composite inputs did not reuse cache key: got %q, want %q", got, first)
	}
}
