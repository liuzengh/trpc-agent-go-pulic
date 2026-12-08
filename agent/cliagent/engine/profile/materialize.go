//
// Tencent is pleased to support the open source community by making trpc-agent-go available.
//
// Copyright (C) 2025 Tencent.  All rights reserved.
//
// trpc-agent-go is licensed under the Apache License Version 2.0.
//
//

package profile

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
)

// CreateDedicatedDir creates a clean, isolated Dedicated Profile directory.
// If profileRoot is empty, a temporary directory is created under os.TempDir().
func CreateDedicatedDir(profileRoot, prefix string) (dir string, cleanup func() error, err error) {
	if prefix == "" {
		prefix = "cliagent-profile-"
	}
	if profileRoot != "" {
		if err := os.MkdirAll(profileRoot, 0o700); err != nil {
			return "", nil, fmt.Errorf("profile: mkdir root %q: %w", profileRoot, err)
		}
	}
	dir, err = os.MkdirTemp(profileRoot, prefix+"*")
	if err != nil {
		return "", nil, fmt.Errorf("profile: mkdtemp: %w", err)
	}
	return dir, func() error {
		return os.RemoveAll(dir)
	}, nil
}

// CopyBaseLayer copies read-only L1 environment static files into the dedicated
// profile directory without symlinking mutable host credential files.
func CopyBaseLayer(baseDir, dstDir string) error {
	if baseDir == "" {
		return nil
	}
	info, err := os.Stat(baseDir)
	if err != nil {
		return fmt.Errorf("profile: stat base layer %q: %w", baseDir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("profile: base layer %q is not a directory", baseDir)
	}
	return filepath.WalkDir(baseDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(baseDir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		target := filepath.Join(dstDir, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		if d.Type()&os.ModeSymlink != 0 {
			// Never copy symlinks out of a base layer to uphold Redline #4.
			return nil
		}
		return copyFile(path, target)
	})
}

// WriteFileAtomic writes data strictly inside profileDir at relative path relPath.
func WriteFileAtomic(profileDir, relPath string, data []byte, perm os.FileMode) error {
	cleanRel := filepath.Clean(relPath)
	if filepath.IsAbs(cleanRel) || cleanRel == ".." || len(cleanRel) >= 3 && cleanRel[:3] == "../" {
		return fmt.Errorf("profile: invalid relative path %q", relPath)
	}
	full := filepath.Join(profileDir, cleanRel)
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		return err
	}
	if perm == 0 {
		perm = 0o600
	}
	return os.WriteFile(full, data, perm)
}

// HashDir computes a deterministic SHA-256 hash over all relative file paths
// and file contents inside dir for BootFingerprint stability.
func HashDir(dir string) (string, error) {
	var files []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(files)

	h := sha256.New()
	for _, rel := range files {
		_, _ = io.WriteString(h, rel)
		_, _ = h.Write([]byte{0})
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			return "", err
		}
		_, _ = h.Write(data)
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// HashStrings computes a deterministic SHA-256 hex digest over ordered strings.
func HashStrings(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = io.WriteString(h, p)
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
