//go:build windows

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRuntimeManifestVerification(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "ffmpeg.exe")
	dll := filepath.Join(dir, "avcodec.dll")
	os.WriteFile(exe, []byte("exe"), 0o644)
	os.WriteFile(dll, []byte("dll"), 0o644)
	if err := writeRuntimeManifest(dir, runtimeManifest{Tool: "ffmpeg", Version: "9.0.2"}); err != nil {
		t.Fatal(err)
	}
	want, err := runtimeExpectedHashes(dir, exe, "ffmpeg")
	if err != nil || len(want) != 2 {
		t.Fatalf("expected exe+dll hashes, got %v, %v", want, err)
	}
	for name, digest := range want {
		if err := verifyFileSHA256(filepath.Join(dir, name), digest); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	os.WriteFile(dll, []byte("tampered"), 0o644)
	if err := verifyFileSHA256(dll, want["avcodec.dll"]); err == nil {
		t.Fatal("tampered DLL must fail verification")
	}
	if _, err := runtimeExpectedHashes(dir, filepath.Join(dir, "other.exe"), "ffmpeg"); err == nil {
		t.Fatal("file outside the manifest must be rejected")
	}
}
