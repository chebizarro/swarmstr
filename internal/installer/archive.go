package installer

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// A CLI archive is exactly two flattened regular files. Do not delegate path
// interpretation, link handling, permissions or overwrite semantics to tar.
func readPair(path, osName string, handle func(string, io.Reader) error) error {
	names := []string{"metiq", "metiqd"}
	if osName == "windows" {
		names = []string{"metiq.exe", "metiqd.exe"}
	}
	seen := map[string]bool{}
	entry := func(name string, size int64, regular bool, r io.Reader) error {
		if (name != names[0] && name != names[1]) || seen[name] || !regular || size <= 0 || size > 512<<20 {
			return fmt.Errorf("unsafe path, type, size or duplicate archive entry %q", name)
		}
		seen[name] = true
		return handle(name, r)
	}
	if osName == "windows" {
		z, err := zip.OpenReader(path)
		if err != nil {
			return err
		}
		defer z.Close()
		for _, f := range z.File {
			r, err := f.Open()
			if err != nil {
				return err
			}
			err = entry(f.Name, int64(f.UncompressedSize64), f.Mode().IsRegular(), r)
			if err = errors.Join(err, r.Close()); err != nil {
				return err
			}
		}
	} else {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		gz, err := gzip.NewReader(f)
		if err != nil {
			return err
		}
		defer gz.Close()
		tr := tar.NewReader(gz)
		for {
			h, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return err
			}
			if err := entry(h.Name, h.Size, h.Typeflag == tar.TypeReg, tr); err != nil {
				return err
			}
		}
		if _, err := io.Copy(io.Discard, gz); err != nil {
			return err
		}
	}
	if len(seen) != 2 {
		return errors.New("incomplete CLI archive")
	}
	return nil
}

func copyNew(dst string, src io.Reader, mode os.FileMode) error {
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, src)
	return errors.Join(err, f.Close())
}

func copyFile(dst, src string, mode os.FileMode) error {
	fi, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("not a regular file: %s", src)
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	return copyNew(dst, in, mode)
}

func extractPair(archive, dir, osName string) error {
	return readPair(archive, osName, func(name string, r io.Reader) error {
		return copyNew(filepath.Join(dir, name), r, 0755)
	})
}
