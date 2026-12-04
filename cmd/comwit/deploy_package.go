package main

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/klauspost/compress/zstd"
)

const (
	// Archive path bounds enforced before upload so a rejected file is named
	// locally instead of surfacing as a generic artifact error from the API.
	maxPackagePathBytes      = 4096
	maxPackagePathComponents = 64
)

type packageFile struct {
	name string // slash-separated path relative to the package root
	path string // path on disk
	size int64
}

// validatePackagePath reports why a slash-separated relative path cannot be
// stored in a deployment package.
func validatePackagePath(name string) error {
	if strings.Contains(name, `\`) {
		return errors.New("path contains a backslash")
	}
	if len(name) > maxPackagePathBytes {
		return fmt.Errorf("path is %d bytes; the limit is %d", len(name), maxPackagePathBytes)
	}
	parts := strings.Split(name, "/")
	if len(parts) > maxPackagePathComponents {
		return fmt.Errorf("path has %d components; the limit is %d", len(parts), maxPackagePathComponents)
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("path has an invalid component %q", part)
		}
	}
	return nil
}

// collectPackageFiles lists the regular files under root in byte order of
// their archive paths. Anything that cannot be represented as a regular file
// with a bounded path is an error rather than a silent omission.
func collectPackageFiles(root string) ([]packageFile, error) {
	var files []packageFile
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		name := filepath.ToSlash(rel)
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("cannot package %s: %s is not a regular file; deployment packages accept only regular files", path, describeFileType(d.Type()))
		}
		if err := validatePackagePath(name); err != nil {
			return fmt.Errorf("cannot package %s: %w", path, err)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		files = append(files, packageFile{name: name, path: path, size: info.Size()})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].name < files[j].name })
	return files, nil
}

func describeFileType(mode fs.FileMode) string {
	switch {
	case mode&fs.ModeSymlink != 0:
		return "a symbolic link"
	case mode&fs.ModeNamedPipe != 0:
		return "a named pipe"
	case mode&fs.ModeSocket != 0:
		return "a socket"
	case mode&fs.ModeDevice != 0:
		return "a device"
	default:
		return "a special file"
	}
}

// writePackageArchive writes root as a zstd-compressed GNU tar that holds only
// regular file entries: sorted by path, no "./" prefix, no directory entries,
// and no pax headers. Paths longer than the 100-byte header field use GNU
// long-name records.
func writePackageArchive(w io.Writer, root string) error {
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	files, err := collectPackageFiles(resolved)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return fmt.Errorf("cannot package %s: directory contains no files", root)
	}
	zw, err := zstd.NewWriter(w)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(zw)
	for _, file := range files {
		if err := writePackageFile(tw, file); err != nil {
			_ = zw.Close()
			return fmt.Errorf("package %s: %w", file.path, err)
		}
	}
	if err := tw.Close(); err != nil {
		_ = zw.Close()
		return err
	}
	return zw.Close()
}

func writePackageFile(tw *tar.Writer, file packageFile) error {
	source, err := os.Open(file.path)
	if err != nil {
		return err
	}
	defer source.Close()
	header := &tar.Header{
		Typeflag: tar.TypeReg,
		Name:     file.name,
		Size:     file.size,
		Mode:     0o644,
		Format:   tar.FormatGNU,
	}
	if err := tw.WriteHeader(header); err != nil {
		return err
	}
	written, err := io.Copy(tw, source)
	if err != nil {
		return err
	}
	if written != file.size {
		return fmt.Errorf("file changed while packaging: read %d of %d bytes", written, file.size)
	}
	return nil
}

func packageForUpload(path string, stderr io.Writer) (string, func(), error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", nil, err
	}
	if !info.IsDir() {
		return path, nil, nil
	}
	tmp, err := os.CreateTemp("", "comwit-package-*.tar.zst")
	if err != nil {
		return "", nil, err
	}
	tmpPath := tmp.Name()
	fmt.Fprintf(stderr, "packing %s -> %s\n", path, tmpPath)
	err = writePackageArchive(tmp, path)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(tmpPath)
		return "", nil, err
	}
	return tmpPath, func() { _ = os.Remove(tmpPath) }, nil
}
