//go:build windows

package main

// FuzzExtractZipSubset feeds the runtime-archive extractor. The archive is
// SHA-256-verified before extraction in production, but the extractor itself
// must hold on arbitrary bytes: no panic, and every extracted file stays
// under destRoot no matter what entry names the zip carries.

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func FuzzExtractZipSubset(f *testing.F) {
	tmpRoot := f.TempDir()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("ffmpeg/bin/ffmpeg.exe")
	w.Write([]byte("MZ"))
	w, _ = zw.Create("ffmpeg/presets/in.txt")
	w.Write([]byte("x"))
	zw.Close()
	f.Add(buf.Bytes())
	f.Add([]byte(nil))
	f.Fuzz(func(t *testing.T, data []byte) {
		// A fresh folder per iteration: the shared root accumulates.
		work, err := os.MkdirTemp(tmpRoot, "iter-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(work)
		zipPath := filepath.Join(work, "in.zip")
		if err := os.WriteFile(zipPath, data, 0o600); err != nil {
			t.Fatal(err)
		}
		destRoot := filepath.Join(work, "dest")
		// Map entry names through unchanged so traversal attempts ("../x",
		// absolute paths) reach the pathWithin check.
		err = extractZipSubset(zipPath, destRoot, func(name string) (string, bool) {
			return name, name != "" && !strings.HasSuffix(name, "/")
		})
		if err != nil {
			return
		}
		// extractZipSubset removes the zip itself; anything left in work
		// outside destRoot escaped the destination.
		filepath.WalkDir(work, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() && !pathWithin(path, destRoot) {
				t.Fatalf("extracted %q outside %q", path, destRoot)
			}
			return nil
		})
	})
}
