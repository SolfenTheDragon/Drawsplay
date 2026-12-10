//go:build linux

package main

// FuzzExtractLinuxBundle feeds the tar.gz updater parser. In production the
// bundle passed the Ed25519 SHA256SUMS signature before reaching here, but
// the parser must also hold on arbitrary bytes: no panic, an extracted host
// stays inside hostDir, and bundled files stay under the size cap.

import (
	"os"
	"path/filepath"
	"testing"
)

func FuzzExtractLinuxBundle(f *testing.F) {
	dir := f.TempDir()
	f.Add([]byte(nil))
	f.Fuzz(func(t *testing.T, data []byte) {
		bundle := filepath.Join(dir, "bundle.tar.gz")
		if err := os.WriteFile(bundle, data, 0o600); err != nil {
			t.Fatal(err)
		}
		newHost, files, err := extractLinuxBundle(bundle, dir)
		if newHost != "" {
			if !pathWithin(newHost, dir) {
				t.Fatalf("extracted host %q escapes %q", newHost, dir)
			}
			os.Remove(newHost)
		}
		if err != nil {
			return
		}
		for name, content := range files {
			if len(content) > maxBundledFileBytes {
				t.Fatalf("bundled %s is %d bytes, over the %d byte cap", name, len(content), maxBundledFileBytes)
			}
		}
	})
}
