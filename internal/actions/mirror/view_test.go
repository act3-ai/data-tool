package mirror

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	specs "github.com/opencontainers/image-spec/specs-go"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/content/memory"
)

type testBlob struct {
	desc ocispec.Descriptor
	data []byte
}

type testImage struct {
	manifest, config, layer ocispec.Descriptor
	size                    int64 // Manifest, config, own layer, and shared layer.
}

// fixture is two tagged images, a (linux/amd64) and b (linux/arm64/v8), that
// share one layer. b is larger, so stats list it first.
type fixture struct {
	blobs  []testBlob
	index  ocispec.Index
	shared ocispec.Descriptor
	a, b   testImage
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{index: ocispec.Index{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ocispec.MediaTypeImageIndex}}
	f.shared = f.add(t, ocispec.MediaTypeImageLayerGzip, []byte("shared layer"))
	f.a = f.image(t, "example.com/app:a", ocispec.Platform{OS: "linux", Architecture: "amd64"}, "layer a")
	f.b = f.image(t, "example.com/app:b", ocispec.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"}, "layer b is the bigger layer")
	return f
}

// add stores v (raw bytes, otherwise JSON-encoded) and returns its descriptor.
func (f *fixture) add(t *testing.T, mediaType string, v any) ocispec.Descriptor {
	t.Helper()
	data, ok := v.([]byte)
	if !ok {
		var err error
		data, err = json.Marshal(v)
		must(t, err)
	}
	desc := content.NewDescriptorFromBytes(mediaType, data)
	f.blobs = append(f.blobs, testBlob{desc, data})
	return desc
}

// image stores a tagged image over the shared layer plus one layer of its own.
func (f *fixture) image(t *testing.T, name string, platform ocispec.Platform, layer string) testImage {
	t.Helper()
	img := testImage{
		config: f.add(t, ocispec.MediaTypeImageConfig, ocispec.Image{Platform: platform}),
		layer:  f.add(t, ocispec.MediaTypeImageLayerGzip, []byte(layer)),
	}
	img.manifest = f.add(t, ocispec.MediaTypeImageManifest, ocispec.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    img.config,
		Layers:    []ocispec.Descriptor{f.shared, img.layer},
	})
	img.size = img.manifest.Size + img.config.Size + img.layer.Size + f.shared.Size
	tagged := img.manifest
	tagged.Annotations = map[string]string{ocispec.AnnotationRefName: name}
	f.index.Manifests = append(f.index.Manifests, tagged)
	return img
}

// store loads the fixture into a memory store, leaving out missing.
func (f *fixture) store(t *testing.T, missing ...ocispec.Descriptor) *memory.Store {
	t.Helper()
	s := memory.New()
	for _, b := range f.blobs {
		if !slices.ContainsFunc(missing, func(d ocispec.Descriptor) bool { return d.Digest == b.desc.Digest }) {
			must(t, s.Push(context.Background(), b.desc, bytes.NewReader(b.data)))
		}
	}
	return s
}

type tarEntry struct {
	name string
	body []byte
}

// entries lists the fixture's OCI-layout files, index.json last.
func (f *fixture) entries(t *testing.T) []tarEntry {
	t.Helper()
	index, err := json.Marshal(f.index)
	must(t, err)
	entries := []tarEntry{{ocispec.ImageLayoutFile, []byte(`{"imageLayoutVersion":"1.0.0"}`)}}
	for _, b := range f.blobs {
		d := b.desc.Digest
		entries = append(entries, tarEntry{path.Join(ocispec.ImageBlobsDir, d.Algorithm().String(), d.Encoded()), b.data})
	}
	return append(entries, tarEntry{ocispec.ImageIndexFile, index})
}

// writeDir writes the fixture as an OCI-layout directory.
func (f *fixture) writeDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, e := range f.entries(t) {
		target := filepath.Join(dir, filepath.FromSlash(e.name))
		must(t, os.MkdirAll(filepath.Dir(target), 0o700))
		must(t, os.WriteFile(target, e.body, 0o600))
	}
	return dir
}

// writeTar writes entries as a tarball. A nil compress writes a plain tar.
func writeTar(t *testing.T, entries []tarEntry, compress func(io.Writer) io.WriteCloser) string {
	t.Helper()
	name := filepath.Join(t.TempDir(), "layout.tar")
	file, err := os.Create(name)
	must(t, err)
	var w io.Writer = file
	var zw io.WriteCloser
	if compress != nil {
		zw = compress(file)
		w = zw
	}
	tw := tar.NewWriter(w)
	for _, e := range entries {
		must(t, tw.WriteHeader(&tar.Header{Name: e.name, Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(e.body))}))
		_, err := tw.Write(e.body)
		must(t, err)
	}
	must(t, tw.Close())
	if zw != nil {
		must(t, zw.Close())
	}
	must(t, file.Close())
	return name
}

func gzipWriter(w io.Writer) io.WriteCloser { return gzip.NewWriter(w) }

func zstdWriter(w io.Writer) io.WriteCloser {
	enc, _ := zstd.NewWriter(w) // Only fails on invalid options.
	return enc
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestFormatBytes(t *testing.T) {
	for n, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1536: "1.5 KiB", 5 << 30: "5.0 GiB", math.MaxInt64: "8.0 EiB"} {
		if got := formatBytes(n); got != want {
			t.Errorf("formatBytes(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestFormatPlatform(t *testing.T) {
	tests := []struct {
		p    *ocispec.Platform
		want string
	}{
		{nil, ""},
		{&ocispec.Platform{OS: "linux", Architecture: "amd64"}, "linux/amd64"},
		{&ocispec.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"}, "linux/arm64/v8"},
		{&ocispec.Platform{OS: "unknown", Architecture: "unknown"}, ""},
	}
	for _, tt := range tests {
		if got := formatPlatform(tt.p); got != tt.want {
			t.Errorf("formatPlatform(%v) = %q, want %q", tt.p, got, tt.want)
		}
	}
}

func TestWalkReference(t *testing.T) {
	f := newFixture(t)
	tests := []struct {
		name          string
		missing       []ocispec.Descriptor
		wantPlatforms []string
	}{
		{"complete", nil, []string{"linux/amd64"}},
		{"missing layer", []ocispec.Descriptor{f.a.layer}, []string{"linux/amd64"}},
		{"missing config drops platform", []ocispec.Descriptor{f.a.config}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ref, err := walkReference(context.Background(), f.store(t, tt.missing...), f.a.manifest)
			must(t, err)
			// Sizes come from descriptors, so missing blobs still count.
			if ref.size != f.a.size {
				t.Errorf("size = %d, want %d", ref.size, f.a.size)
			}
			if len(ref.missing) != len(tt.missing) {
				t.Errorf("missing = %v, want %d blob(s)", ref.missing, len(tt.missing))
			}
			if !slices.Equal(ref.platforms, tt.wantPlatforms) {
				t.Errorf("platforms = %q, want %q", ref.platforms, tt.wantPlatforms)
			}
		})
	}
}

func TestPrintReferences(t *testing.T) {
	f := newFixture(t)
	for platforms, want := range map[bool]string{
		false: "example.com/app:a\nexample.com/app:b\n",
		true:  "example.com/app:a,linux/amd64\nexample.com/app:b,linux/arm64/v8\n",
	} {
		var out bytes.Buffer
		must(t, printReferences(context.Background(), &out, f.index, f.store(t), platforms))
		if out.String() != want {
			t.Errorf("platforms=%v: got\n%s\nwant\n%s", platforms, out.String(), want)
		}
	}
}

func TestPrintStats(t *testing.T) {
	f := newFixture(t)
	var out bytes.Buffer
	must(t, printStats(context.Background(), &out, f.index, f.store(t, f.b.layer), true))

	shared := formatBytes(f.shared.Size)
	missing := fmt.Sprintf("1 (%s)", formatBytes(f.b.layer.Size))
	want := [][]string{
		{"REFERENCE", "SIZE", "UNIQUE", "SHARED", "MISSING", "PLATFORMS"},
		{"example.com/app:b", formatBytes(f.b.size), formatBytes(f.b.size - f.shared.Size), shared, missing, "linux/arm64/v8"},
		{"example.com/app:a", formatBytes(f.a.size), formatBytes(f.a.size - f.shared.Size), shared, "0", "linux/amd64"},
		{""},
		{"references:", "2"},
		{"blobs:", "7", "missing: " + missing},
		{"stored:", formatBytes(f.a.size + f.b.size - f.shared.Size)},
		{"saved by dedup:", shared},
	}
	// Tabwriter pads cells with 3+ spaces; cells like "12 B" only contain single spaces.
	gap := regexp.MustCompile(`\s{3,}`)
	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	if len(lines) != len(want) {
		t.Fatalf("got %d lines, want %d:\n%s", len(lines), len(want), out.String())
	}
	for i, line := range lines {
		if got := gap.Split(strings.TrimSpace(line), -1); !slices.Equal(got, want[i]) {
			t.Errorf("line %d = %q, want %q", i, got, want[i])
		}
	}
}

func TestOpenViewInput(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	entries := f.entries(t)
	inputs := map[string]string{
		"directory": f.writeDir(t),
		"tar":       writeTar(t, entries, nil),
		"tar.gz":    writeTar(t, entries, gzipWriter),
		"tar.zst":   writeTar(t, entries, zstdWriter),
	}
	for name, input := range inputs {
		t.Run(name, func(t *testing.T) {
			index, store, err := openViewInput(ctx, input, t.TempDir())
			must(t, err)
			if len(index.Manifests) != 2 || index.Manifests[0].Annotations[ocispec.AnnotationRefName] != "example.com/app:a" {
				t.Errorf("manifests = %v, want a then b in index.json order", index.Manifests)
			}
			if ok, err := store.Exists(ctx, f.b.layer); !ok || err != nil {
				t.Errorf("Exists(layer b) = %v, %v; want true, nil", ok, err)
			}
		})
	}
	t.Run("reference without tag", func(t *testing.T) {
		if _, _, err := openViewInput(ctx, "example.com/app", t.TempDir()); err == nil {
			t.Error("expected an error")
		}
	})
}

func TestExtractViewTar(t *testing.T) {
	ctx := context.Background()
	t.Run("last index.json wins", func(t *testing.T) {
		dir := t.TempDir()
		archive := writeTar(t, []tarEntry{{ocispec.ImageIndexFile, []byte("first")}, {ocispec.ImageIndexFile, []byte("second")}}, nil)
		must(t, extractViewTar(ctx, archive, dir))
		got, err := os.ReadFile(filepath.Join(dir, ocispec.ImageIndexFile))
		must(t, err)
		if string(got) != "second" {
			t.Errorf("index.json = %q, want %q", got, "second")
		}
	})
	for name, entries := range map[string][]tarEntry{
		"duplicate blob": {{"blobs/x", []byte("1")}, {"blobs/x", []byte("2")}},
		"unsafe path":    {{"../evil", []byte("x")}},
	} {
		t.Run(name, func(t *testing.T) {
			if err := extractViewTar(ctx, writeTar(t, entries, nil), t.TempDir()); err == nil {
				t.Error("expected an error")
			}
		})
	}
}

func TestView_Run(t *testing.T) {
	var out bytes.Buffer
	must(t, (&View{}).Run(context.Background(), &out, io.Discard, newFixture(t).writeDir(t)))
	if want := "example.com/app:a\nexample.com/app:b\n"; out.String() != want {
		t.Errorf("output = %q, want %q", out.String(), want)
	}
}
