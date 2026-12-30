// internal/agent/rootfs/builder.go
package rootfs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// Builder builds ext4 rootfs disk images from OCI images.
// Use BuildVM for any image that a guest can write to.
type Builder struct {
	// CacheDir is the directory where ext4 images are stored.
	// Example: /var/lib/imp/images
	CacheDir string

	// Insecure allows connecting to registries over plain HTTP.
	// Set true only in tests that use httptest servers.
	Insecure     bool
	privateDisk  bool
	existingOnly bool
}

// Build returns the path to a ready-to-use ext4 image for imageRef.
// opts are applied to the extracted layer directory before building the ext4.
// Options and composite layers are part of the cache key.
// Blocks until the image is built. Subsequent calls with the same manifest digest return immediately.
func (b *Builder) Build(ctx context.Context, imageRef string, opts ...BuildOption) (string, error) {
	img, err := b.pullImage(ctx, imageRef)
	if err != nil {
		return "", err
	}
	return b.buildFromImage(ctx, img, opts...)
}

// BuildComposite fetches baseImage, overlays each image in extraLayers on top
// (in order), then builds an ext4 rootfs from the resulting composite image.
// Empty strings in extraLayers are filtered out; if none remain the call is
// equivalent to Build.
func (b *Builder) BuildComposite(ctx context.Context, baseImage string, extraLayers []string, opts ...BuildOption) (string, error) {
	// Filter empty strings without aliasing the caller's backing array.
	filtered := make([]string, 0, len(extraLayers))
	for _, l := range extraLayers {
		if l != "" {
			filtered = append(filtered, l)
		}
	}

	// No extra layers — fall through to regular Build.
	if len(filtered) == 0 {
		return b.Build(ctx, baseImage, opts...)
	}

	// Fetch base image.
	img, err := b.pullImage(ctx, baseImage)
	if err != nil {
		return "", err
	}

	baseDigest, err := img.Digest()
	if err != nil {
		return "", fmt.Errorf("digest base image: %w", err)
	}
	compositeInputs := []string{baseDigest.Hex}

	// Overlay each extra layer image on top of the base.
	for _, layerRef := range filtered {
		extra, err := b.pullImage(ctx, layerRef)
		if err != nil {
			return "", fmt.Errorf("pull extra layer %q: %w", layerRef, err)
		}
		layerDigest, err := extra.Digest()
		if err != nil {
			return "", fmt.Errorf("digest extra layer %q: %w", layerRef, err)
		}
		compositeInputs = append(compositeInputs, layerDigest.Hex)
		layers, err := extra.Layers()
		if err != nil {
			return "", fmt.Errorf("get layers from %q: %w", layerRef, err)
		}
		img, err = mutate.AppendLayers(img, layers...)
		if err != nil {
			return "", fmt.Errorf("append layers from %q: %w", layerRef, err)
		}
	}

	return b.buildFromImageWithIdentity(ctx, img, compositeCacheKey(compositeInputs), opts...)
}

// buildFromImage builds an ext4 rootfs from an already-fetched v1.Image.
func (b *Builder) buildFromImage(ctx context.Context, img v1.Image, opts ...BuildOption) (string, error) {
	return b.buildFromImageWithIdentity(ctx, img, "", opts...)
}

func (b *Builder) buildFromImageWithIdentity(ctx context.Context, img v1.Image, identity string, opts ...BuildOption) (string, error) {
	// Resolve manifest digest → cache key.
	digest, err := img.Digest()
	if err != nil {
		return "", fmt.Errorf("digest: %w", err)
	}

	// Check cache — return immediately if already built.
	cacheKey := digest.Hex
	if identity != "" {
		cacheKey += "-" + identity
	}
	if suffix := optionsCacheKey(opts); suffix != "" {
		cacheKey += "-" + suffix
	}
	if b.privateDisk {
		// Composite, agent and environment digests together can exceed NAME_MAX.
		cacheKey = fmt.Sprintf("%x", sha256.Sum256([]byte(cacheKey)))
	}
	dest := b.cachePath(cacheKey)
	if info, err := os.Lstat(dest); err == nil {
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("root disk is not a regular file")
		}
		return dest, nil
	} else if b.existingOnly || !os.IsNotExist(err) {
		return "", fmt.Errorf("open existing root disk: %w", err)
	}

	// Ensure cache directory exists.
	if err := b.ensureCacheDir(); err != nil {
		return "", fmt.Errorf("cache dir: %w", err)
	}

	// Extract all image layers into a temp directory.
	tmpDir, err := os.MkdirTemp("", "imp-rootfs-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmpDir) //nolint:errcheck

	if err := extractLayers(img, tmpDir); err != nil {
		return "", fmt.Errorf("extract layers: %w", err)
	}

	// Apply build options (e.g. guest agent injection).
	for _, opt := range opts {
		if err := opt.Apply(tmpDir); err != nil {
			return "", fmt.Errorf("build option: %w", err)
		}
	}

	// Write /sbin/init from CMD/ENTRYPOINT.
	if err := writeInit(img, tmpDir); err != nil {
		return "", fmt.Errorf("write init: %w", err)
	}

	// Calculate the minimum size needed for the payload and ext4 metadata.
	size, err := dirSize(tmpDir)
	if err != nil {
		return "", fmt.Errorf("dir size: %w", err)
	}
	sizeMiB := (size + (1024*1024 - 1)) / (1024 * 1024)
	headroomMiB := sizeMiB / 10
	if headroomMiB < 256 {
		headroomMiB = 256
	}
	minimumMiB := sizeMiB + headroomMiB
	imageMiB := minimumMiB
	for _, opt := range opts {
		if sized, ok := opt.(interface{ DiskSizeMiB() int64 }); ok {
			configuredMiB := sized.DiskSizeMiB()
			if configuredMiB < minimumMiB {
				return "", fmt.Errorf("rootfs requires at least %d MiB, configured disk is %d MiB", minimumMiB, configuredMiB)
			}
			imageMiB = configuredMiB
			break
		}
	}

	// Write to a temp file first, then atomically rename to the cache path.
	// This prevents a partially-written file from poisoning the cache.
	tmpExt4 := dest + ".tmp"
	if err := buildExt4(ctx, tmpDir, tmpExt4, imageMiB); err != nil {
		os.Remove(tmpExt4) //nolint:errcheck
		return "", fmt.Errorf("build ext4: %w", err)
	}

	if err := os.Rename(tmpExt4, dest); err != nil {
		os.Remove(tmpExt4) //nolint:errcheck
		return "", fmt.Errorf("rename to cache: %w", err)
	}

	return dest, nil
}

func compositeCacheKey(digests []string) string {
	h := sha256.New()
	for _, digest := range digests {
		_, _ = h.Write([]byte(digest))
		_, _ = h.Write([]byte{'\x00'})
	}
	return "composite-" + hex.EncodeToString(h.Sum(nil))
}

// cachePath returns the expected cache file path for a given manifest digest hex string.
func (b *Builder) cachePath(digestHex string) string {
	return filepath.Join(b.CacheDir, digestHex+".ext4")
}

// ensureCacheDir creates the cache directory if it does not exist.
func (b *Builder) ensureCacheDir() error {
	return os.MkdirAll(b.CacheDir, 0o750)
}

func optionsCacheKey(opts []BuildOption) string {
	if len(opts) == 0 {
		return ""
	}
	keys := make([]string, 0, len(opts))
	for _, opt := range opts {
		key := strings.TrimSpace(opt.CacheKey())
		if key == "" {
			continue
		}
		keys = append(keys, key)
	}
	return strings.Join(keys, "-")
}

// pullImage fetches the image manifest from the registry.
// Layer data is not downloaded here — go-containerregistry fetches layers lazily.
func (b *Builder) pullImage(ctx context.Context, imageRef string) (v1.Image, error) {
	var opts []name.Option
	if b.Insecure {
		opts = append(opts, name.Insecure)
	}
	ref, err := name.ParseReference(imageRef, opts...)
	if err != nil {
		return nil, fmt.Errorf("parse reference %q: %w", imageRef, err)
	}
	img, err := remote.Image(ref, remote.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("fetch image %q: %w", imageRef, err)
	}
	return img, nil
}
