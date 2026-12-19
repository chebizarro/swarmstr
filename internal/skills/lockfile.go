package skills

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const LockfileName = "skill.lock.json"

// InstallRecord records observed source and verification, not granted privileges.
type InstallRecord struct {
	Version  int    `json:"version"`
	Source   string `json:"source"`
	Origin   string `json:"origin"`
	Revision string `json:"revision,omitempty"`
	Digest   string `json:"sha256"`
	Trust    string `json:"trust"`
	Scan     string `json:"scan"`
}

func ReadInstallRecord(dir string) (InstallRecord, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return InstallRecord{}, err
	}
	defer root.Close()
	f, err := root.Open(LockfileName)
	if os.IsNotExist(err) {
		return InstallRecord{Trust: "unknown", Scan: "unknown"}, nil
	}
	if err != nil {
		return InstallRecord{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return InstallRecord{}, fmt.Errorf("invalid skill lockfile")
	}
	data, err := io.ReadAll(io.LimitReader(f, 8193))
	if err != nil || len(data) > 8192 {
		return InstallRecord{}, fmt.Errorf("invalid skill lockfile")
	}
	var rec InstallRecord
	if json.Unmarshal(data, &rec) != nil || rec.Version != 1 || rec.Trust != "untrusted" || rec.Scan != "lint-passed" {
		return InstallRecord{}, fmt.Errorf("invalid skill lockfile")
	}
	return rec, nil
}

// SnapshotSkillTree copies a bounded regular-file tree (if dest is nonempty)
// and returns its deterministic digest. No symlinks or executable bits survive.
func SnapshotSkillTree(dir, dest string) (string, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	tree := sha256.New()
	var remaining int64 = 32 << 20
	count := 0
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name == "." {
			return nil
		}
		count++
		if count > 4000 {
			return fmt.Errorf("skill tree exceeds file limit")
		}
		if strings.EqualFold(entry.Name(), ".git") {
			return fmt.Errorf("unexpected Git metadata in skill tree")
		}
		if name == LockfileName && dest == "" && entry.Type().IsRegular() {
			return nil
		}
		target := filepath.Join(dest, filepath.FromSlash(name))
		if entry.IsDir() {
			if dest != "" {
				return os.Mkdir(target, 0700)
			}
			return nil
		}
		if !entry.Type().IsRegular() || strings.EqualFold(name, LockfileName) {
			return fmt.Errorf("unsupported skill tree entry %q", name)
		}
		f, err := root.Open(name)
		if err != nil {
			return err
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("not a regular skill file: %q", name)
		}
		h := sha256.New()
		var w io.Writer = h
		if dest != "" {
			out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err != nil {
				return err
			}
			defer out.Close()
			w = io.MultiWriter(h, out)
		}
		n, err := io.Copy(w, io.LimitReader(f, remaining+1))
		if err != nil {
			return err
		}
		remaining -= n
		if remaining < 0 {
			return fmt.Errorf("skill tree exceeds byte limit")
		}
		_, err = fmt.Fprintf(tree, "%q %x\n", name, h.Sum(nil))
		return err
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(tree.Sum(nil)), nil
}
