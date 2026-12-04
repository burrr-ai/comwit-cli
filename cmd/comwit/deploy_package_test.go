package main

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

type rawTarEntry struct {
	typeflag byte
	name     string
	magic    string
	data     []byte
}

// readRawTar walks 512-byte tar blocks without archive/tar so the tests see
// exactly which records the archive holds, including long-name and pax records.
func readRawTar(t *testing.T, archive []byte) []rawTarEntry {
	t.Helper()
	var entries []rawTarEntry
	for offset := 0; offset+512 <= len(archive); {
		block := archive[offset : offset+512]
		offset += 512
		if bytes.Equal(block, make([]byte, 512)) {
			break
		}
		sizeField := strings.Trim(string(block[124:136]), " \x00")
		var size int
		for _, digit := range sizeField {
			if digit < '0' || digit > '7' {
				t.Fatalf("size field %q is not octal", sizeField)
			}
			size = size*8 + int(digit-'0')
		}
		padded := (size + 511) / 512 * 512
		if offset+padded > len(archive) {
			t.Fatalf("entry at %d overruns the archive", offset-512)
		}
		entries = append(entries, rawTarEntry{
			typeflag: block[156],
			name:     strings.TrimRight(string(block[0:100]), "\x00"),
			magic:    string(block[257:265]),
			data:     append([]byte(nil), archive[offset:offset+size]...),
		})
		offset += padded
	}
	return entries
}

func packDirectory(t *testing.T, root string) []byte {
	t.Helper()
	var compressed bytes.Buffer
	if err := writePackageArchive(&compressed, root); err != nil {
		t.Fatalf("writePackageArchive: %v", err)
	}
	decoder, err := zstd.NewReader(&compressed)
	if err != nil {
		t.Fatalf("zstd reader: %v", err)
	}
	defer decoder.Close()
	archive, err := io.ReadAll(decoder)
	if err != nil {
		t.Fatalf("decompress package: %v", err)
	}
	return archive
}

func writeTestFile(t *testing.T, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

func packageFixture(t *testing.T) (string, map[string]string) {
	t.Helper()
	longDir := strings.Repeat("deep-directory-name/", 8)
	longName := "bundles/" + longDir + strings.Repeat("n", 120) + ".js"
	if len(longName) <= 255 {
		t.Fatalf("fixture long path is only %d bytes", len(longName))
	}
	files := map[string]string{
		"manifest.json":            `{"version":1}`,
		"static/index.html":        "<html></html>",
		"static/empty.txt":         "",
		"bundles/server.js":        strings.Repeat("server bundle\n", 300),
		"runtime/한글 폴더/설정 파일.json": `{"이름":"값"}`,
		"static/z.css":             "z",
		"static/a.css":             "a",
		"static-extra/file.txt":    "sorts after static/ by byte order",
		longName:                   "long path content",
	}
	root := t.TempDir()
	for name, content := range files {
		writeTestFile(t, root, name, content)
	}
	if err := os.MkdirAll(filepath.Join(root, "empty-dir", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	return root, files
}

func TestWritePackageArchiveUsesGNURegularFileEntriesOnly(t *testing.T) {
	root, files := packageFixture(t)
	entries := readRawTar(t, packDirectory(t, root))

	var names []string
	longNames := 0
	pending := ""
	for _, entry := range entries {
		if entry.magic != "ustar  \x00" {
			t.Fatalf("entry %q has magic %q, want the GNU magic", entry.name, entry.magic)
		}
		switch entry.typeflag {
		case tar.TypeGNULongName:
			longNames++
			pending = strings.TrimRight(string(entry.data), "\x00")
			if len(pending) <= 100 {
				t.Fatalf("long-name record used for %d-byte path %q", len(pending), pending)
			}
		case tar.TypeReg:
			name := entry.name
			if pending != "" {
				name, pending = pending, ""
			}
			if strings.HasPrefix(name, "./") || strings.HasPrefix(name, "/") || strings.HasSuffix(name, "/") {
				t.Fatalf("entry name %q must be a bare relative file path", name)
			}
			want, ok := files[name]
			if !ok {
				t.Fatalf("unexpected entry %q", name)
			}
			if string(entry.data) != want {
				t.Fatalf("entry %q content mismatch", name)
			}
			names = append(names, name)
		default:
			t.Fatalf("entry %q has typeflag %q; only regular files and GNU long names are allowed", entry.name, entry.typeflag)
		}
	}
	if len(names) != len(files) {
		t.Fatalf("archive has %d files, want %d", len(names), len(files))
	}
	if !sort.StringsAreSorted(names) {
		t.Fatalf("entries are not sorted by path: %q", names)
	}
	if longNames != 1 {
		t.Fatalf("archive has %d long-name records, want 1", longNames)
	}
}

func TestWritePackageArchiveRoundTripsThroughTarReader(t *testing.T) {
	root, files := packageFixture(t)
	reader := tar.NewReader(bytes.NewReader(packDirectory(t, root)))
	seen := map[string]bool{}
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read package: %v", err)
		}
		if header.Typeflag != tar.TypeReg {
			t.Fatalf("entry %q has typeflag %q", header.Name, header.Typeflag)
		}
		if header.Format != tar.FormatGNU {
			t.Fatalf("entry %q has format %v, want GNU", header.Name, header.Format)
		}
		if len(header.PAXRecords) != 0 {
			t.Fatalf("entry %q carries pax records %v", header.Name, header.PAXRecords)
		}
		content, err := io.ReadAll(reader)
		if err != nil {
			t.Fatalf("read %q: %v", header.Name, err)
		}
		if want, ok := files[header.Name]; !ok || string(content) != want {
			t.Fatalf("entry %q does not match the source file", header.Name)
		}
		seen[header.Name] = true
	}
	if len(seen) != len(files) {
		t.Fatalf("read %d files, want %d", len(seen), len(files))
	}
}

func TestWritePackageArchiveIsDeterministic(t *testing.T) {
	root, _ := packageFixture(t)
	if !bytes.Equal(packDirectory(t, root), packDirectory(t, root)) {
		t.Fatal("packing the same directory twice produced different archives")
	}
}

func TestWritePackageArchiveRejectsSymlink(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "manifest.json", "{}")
	if err := os.Symlink("manifest.json", filepath.Join(root, "link.json")); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	err := writePackageArchive(io.Discard, root)
	if err == nil || !strings.Contains(err.Error(), "link.json") || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("error = %v, want a symbolic link error naming link.json", err)
	}
}

func TestWritePackageArchiveRejectsSymlinkedDirectory(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "static/index.html", "x")
	if err := os.Symlink("static", filepath.Join(root, "public")); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	err := writePackageArchive(io.Discard, root)
	if err == nil || !strings.Contains(err.Error(), "public") || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("error = %v, want a symbolic link error naming public", err)
	}
}

func TestWritePackageArchiveRejectsTooManyPathComponents(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, strings.Repeat("d/", maxPackagePathComponents-1)+"ok.txt", "x")
	if err := writePackageArchive(io.Discard, root); err != nil {
		t.Fatalf("path at the component limit: %v", err)
	}
	writeTestFile(t, root, strings.Repeat("e/", maxPackagePathComponents)+"deep.txt", "x")
	err := writePackageArchive(io.Discard, root)
	if err == nil || !strings.Contains(err.Error(), "deep.txt") || !strings.Contains(err.Error(), "components") {
		t.Fatalf("error = %v, want a component limit error naming deep.txt", err)
	}
}

func TestWritePackageArchiveRejectsBackslashInName(t *testing.T) {
	if filepath.Separator == '\\' {
		t.Skip("backslash is the path separator on this platform")
	}
	root := t.TempDir()
	writeTestFile(t, root, `static/a\b.txt`, "x")
	err := writePackageArchive(io.Discard, root)
	if err == nil || !strings.Contains(err.Error(), `a\b.txt`) || !strings.Contains(err.Error(), "backslash") {
		t.Fatalf("error = %v, want a backslash error naming the file", err)
	}
}

func TestWritePackageArchiveRejectsEmptyDirectory(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writePackageArchive(io.Discard, root); err == nil || !strings.Contains(err.Error(), "no files") {
		t.Fatalf("error = %v, want a no-files error", err)
	}
}

func TestValidatePackagePath(t *testing.T) {
	atLimit := strings.Repeat("a", maxPackagePathBytes)
	for _, name := range []string{"manifest.json", "static/한글.txt", "..hidden/.env", atLimit} {
		if err := validatePackagePath(name); err != nil {
			t.Errorf("validatePackagePath(%.40q) = %v, want nil", name, err)
		}
	}
	for name, want := range map[string]string{
		atLimit + "a": "4097 bytes",
		`a\b`:         "backslash",
		"a//b":        "invalid component",
		"./a":         "invalid component",
		"a/../b":      "invalid component",
		"/a":          "invalid component",
		strings.Repeat("a/", maxPackagePathComponents) + "b": "65 components",
	} {
		if err := validatePackagePath(name); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("validatePackagePath(%.40q) = %v, want an error containing %q", name, err, want)
		}
	}
}

func TestPackageForUploadKeepsPrebuiltFile(t *testing.T) {
	prebuilt := filepath.Join(t.TempDir(), "app.tar.zst")
	if err := os.WriteFile(prebuilt, []byte("prebuilt bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	path, cleanup, err := packageForUpload(prebuilt, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if path != prebuilt || cleanup != nil {
		t.Fatalf("packageForUpload = (%q, cleanup set=%t), want the prebuilt path untouched", path, cleanup != nil)
	}
	if content, err := os.ReadFile(prebuilt); err != nil || string(content) != "prebuilt bytes" {
		t.Fatalf("prebuilt file changed: %q, %v", content, err)
	}
}

func TestPackageForUploadPacksDirectoryAndCleansUp(t *testing.T) {
	root, files := packageFixture(t)
	var stderr bytes.Buffer
	path, cleanup, err := packageForUpload(root, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if cleanup == nil {
		t.Fatal("packing a directory must return a cleanup function")
	}
	compressed, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	decoder, err := zstd.NewReader(bytes.NewReader(compressed))
	if err != nil {
		t.Fatal(err)
	}
	defer decoder.Close()
	reader := tar.NewReader(decoder)
	count := 0
	for {
		if _, err := reader.Next(); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		count++
	}
	if count != len(files) {
		t.Fatalf("package has %d files, want %d", count, len(files))
	}
	cleanup()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("temporary package still exists after cleanup: %v", err)
	}
}

func TestPackageForUploadRemovesTemporaryFileOnError(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, root, "manifest.json", "{}")
	if err := os.Symlink("manifest.json", filepath.Join(root, "link.json")); err != nil {
		t.Skipf("symlinks are unavailable: %v", err)
	}
	var stderr bytes.Buffer
	if _, _, err := packageForUpload(root, &stderr); err == nil {
		t.Fatal("packageForUpload must fail for a directory with a symbolic link")
	}
	fields := strings.Fields(stderr.String())
	tmpPath := fields[len(fields)-1]
	if _, err := os.Stat(tmpPath); !os.IsNotExist(err) {
		t.Fatalf("temporary package %s was left behind: %v", tmpPath, err)
	}
}
