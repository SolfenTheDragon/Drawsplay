//go:build windows

package main

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

// ffmpeg is the only tool DrawSplay downloads. The latest DrawSplay release
// publishes ffmpeg-manifest.json (see ffmpeg_manifest.go): the gyan.dev and
// BtbN archives the release approves, per Windows architecture, with the
// SHA-256 each archive is checked against after download. The host never
// queries the publishers' APIs itself — a release without a manifest is an
// error, and the user puts ffmpeg on PATH or updates DrawSplay.
//
// adb is never downloaded: the adb tunnel is opt-in and users who enable it
// install platform-tools themselves.
const runtimeManifestName = "drawsplay-runtime.json"

// legacyRuntimeHashes verifies runtimes installed by releases that pinned
// ffmpeg 8.0.1 and predate the install manifest.
var legacyRuntimeHashes = map[string]map[string]string{
	"ffmpeg": {
		"ffmpeg.exe": "5af82a0d4fe2b9eae211b967332ea97edfc51c6b328ca35b827e73eac560dc0d",
	},
}

// runtimeManifest records what was installed and the SHA-256 of every
// executable and DLL, so a later resolve only trusts unmodified files.
type runtimeManifest struct {
	Tool    string            `json:"tool"`
	Version string            `json:"version"`
	Source  string            `json:"source"`
	URL     string            `json:"url"`
	Files   map[string]string `json:"files"`
}

// installBundledTool downloads the ffmpeg the release manifest approves
// next to the host executable. It is only used when the user left the
// default bare tool name in settings and no existing tool was found.
func installBundledTool(tool string) (string, error) {
	if tool != "ffmpeg" {
		// Not auto-installed; resolveTool falls back to the configured name.
		return "", nil
	}
	exeDir, err := executableDir()
	if err != nil {
		return "", err
	}
	destDir := filepath.Join(exeDir, "runtime", "ffmpeg")
	if err := installFFmpeg(destDir); err != nil {
		return "", err
	}
	exe := filepath.Join(destDir, "ffmpeg.exe")
	if !fileExists(exe) {
		return "", fmt.Errorf("ffmpeg install finished but %s is missing", exe)
	}
	return exe, nil
}

// installFFmpeg installs a manifest-approved ffmpeg into destDir, replacing
// any previous runtime only once the new one is complete.
func installFFmpeg(destDir string) error {
	if err := requireSupportedWindows(); err != nil {
		return err
	}
	arch := windowsNativeArch()
	candidates, err := latestFFmpegArchives(arch)
	if err != nil {
		return err
	}
	var errs []error
	for _, archive := range candidates {
		if err := installRuntimeArchive("ffmpeg", destDir, archive); err != nil {
			log.Printf("ffmpeg %s from %s could not be installed: %v", archive.Version, archive.Source, err)
			errs = append(errs, fmt.Errorf("%s: %w", archive.Source, err))
			continue
		}
		log.Printf("Installed ffmpeg %s (%s, %s) in %s", archive.Version, archive.Source, arch, destDir)
		return nil
	}
	return errors.Join(errs...)
}

func requireSupportedWindows() error {
	if v := windows.RtlGetVersion(); v.MajorVersion < 10 {
		return fmt.Errorf("current ffmpeg builds need Windows 10 or newer (this is Windows %d.%d)", v.MajorVersion, v.MinorVersion)
	}
	return nil
}

// windowsNativeArch is the OS architecture, which can differ from the host
// binary's (an x64 host emulated on ARM64 Windows).
func windowsNativeArch() string {
	var processMachine, nativeMachine uint16
	if err := windows.IsWow64Process2(windows.CurrentProcess(), &processMachine, &nativeMachine); err == nil {
		switch nativeMachine {
		case 0xAA64: // IMAGE_FILE_MACHINE_ARM64
			return "arm64"
		case 0x8664: // IMAGE_FILE_MACHINE_AMD64
			return "amd64"
		case 0x014C: // IMAGE_FILE_MACHINE_I386
			return "386"
		}
	}
	return runtime.GOARCH
}

// latestFFmpegArchives lists the ffmpeg builds the latest DrawSplay release
// approves for arch, in preference order. The list comes from the release's
// signed ffmpeg manifest: a release without one is an error, never a reason
// to query the publishers' APIs live, or stripping the release assets would
// silently downgrade the host to an unsigned path.
func latestFFmpegArchives(arch string) ([]runtimeArchive, error) {
	if arch != "amd64" && arch != "arm64" {
		return nil, fmt.Errorf("no ffmpeg build is published for Windows %s; install ffmpeg yourself and put it on PATH", arch)
	}
	manifest, err := fetchFFmpegManifest(context.Background(), releaseChecksumsPublicKeyHex)
	if err != nil {
		return nil, err
	}
	return manifest.archivesFor(arch)
}

// installRuntimeArchive downloads, verifies and extracts the archive's bin/
// directory into a staging directory, then swaps it into destDir.
func installRuntimeArchive(tool, destDir string, archive runtimeArchive) error {
	log.Printf("Downloading %s %s (%s) from %s", tool, archive.Version, archive.Source, archive.URL)
	dlDir, err := runtimeDownloadDir(tool)
	if err != nil {
		return err
	}
	defer os.RemoveAll(dlDir)
	zipPath, err := downloadArchive(dlDir, tool, archive.URL, archive.SHA256)
	if err != nil {
		return err
	}
	staging := destDir + ".new"
	if err := os.RemoveAll(staging); err != nil {
		os.Remove(zipPath)
		return fmt.Errorf("clear staging directory: %w", err)
	}
	if err := os.MkdirAll(staging, 0o755); err != nil {
		os.Remove(zipPath)
		return err
	}
	err = extractZipSubset(zipPath, staging, func(name string) (string, bool) {
		n := filepath.ToSlash(name)
		i := strings.Index(n, "/bin/")
		if i < 0 {
			return "", false
		}
		rel := strings.TrimPrefix(n[i+len("/bin/"):], "/")
		if rel == "" || strings.HasSuffix(rel, "/") {
			return "", false
		}
		return rel, true
	})
	if err == nil && !fileExists(filepath.Join(staging, tool+".exe")) {
		err = fmt.Errorf("archive has no %s.exe", tool)
	}
	if err == nil {
		err = writeRuntimeManifest(staging, runtimeManifest{
			Tool: tool, Version: archive.Version, Source: archive.Source, URL: archive.URL,
		})
	}
	if err != nil {
		os.RemoveAll(staging)
		return err
	}
	if err := os.RemoveAll(destDir); err != nil {
		os.RemoveAll(staging)
		return fmt.Errorf("clear previous %s runtime: %w", tool, err)
	}
	if err := os.Rename(staging, destDir); err != nil {
		os.RemoveAll(staging)
		return fmt.Errorf("activate %s runtime: %w", tool, err)
	}
	return nil
}

func isRuntimeBinary(name string) bool {
	ext := strings.ToLower(filepath.Ext(name))
	return ext == ".exe" || ext == ".dll"
}

func writeRuntimeManifest(dir string, m runtimeManifest) error {
	m.Files = map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !isRuntimeBinary(path) {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		digest, err := fileSHA256(path)
		if err != nil {
			return err
		}
		m.Files[filepath.ToSlash(rel)] = digest
		return nil
	})
	if err != nil {
		return fmt.Errorf("hash runtime files: %w", err)
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, runtimeManifestName), data, 0o644)
}

// Runtime auto-download directories are never trusted merely because an
// executable is present. Verify the executable and its DLLs against the
// install manifest (or the legacy pinned hashes) before using it.
func verifyBundledToolCandidate(candidate, tool string) bool {
	exeDir, err := executableDir()
	if err != nil {
		return false
	}
	runtimeRoot := filepath.Join(exeDir, "runtime", tool)
	if !pathWithin(candidate, runtimeRoot) {
		return true // packaged, non-auto-downloaded bundle
	}
	hashes, err := runtimeExpectedHashes(runtimeRoot, candidate, tool)
	if err != nil {
		log.Printf("Ignoring unverified bundled %s runtime (%s): %v", tool, candidate, err)
		return false
	}
	for name, digest := range hashes {
		path := filepath.Join(runtimeRoot, filepath.FromSlash(name))
		if err := verifyFileSHA256(path, digest); err != nil {
			log.Printf("Ignoring unverified bundled %s runtime (%s): %v", tool, path, err)
			return false
		}
	}
	return true
}

// runtimeExpectedHashes returns the files to verify for candidate: the
// candidate itself plus every DLL it may load from the runtime directory.
func runtimeExpectedHashes(runtimeRoot, candidate, tool string) (map[string]string, error) {
	data, err := os.ReadFile(filepath.Join(runtimeRoot, runtimeManifestName))
	if errors.Is(err, os.ErrNotExist) {
		if legacy := legacyRuntimeHashes[tool]; legacy != nil {
			return legacy, nil
		}
		return nil, errors.New("no install manifest")
	}
	if err != nil {
		return nil, err
	}
	var m runtimeManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("read install manifest: %w", err)
	}
	rel, err := filepath.Rel(runtimeRoot, candidate)
	if err != nil {
		return nil, err
	}
	rel = filepath.ToSlash(rel)
	digest, ok := m.Files[rel]
	if !ok {
		return nil, fmt.Errorf("%s is not in the install manifest", rel)
	}
	want := map[string]string{rel: digest}
	for name, d := range m.Files {
		if strings.EqualFold(filepath.Ext(name), ".dll") {
			want[name] = d
		}
	}
	return want, nil
}

// maxRuntimeArchiveBytes bounds an ffmpeg build download (about 200 MiB today).
const maxRuntimeArchiveBytes = 1 << 30

// runtimeDownloadDir is a fresh folder for one runtime download. The
// archive is hash-checked and then opened again to extract it, so an
// elevated install (which extracts into Program Files) keeps it where only
// SYSTEM and Administrators can write: its %TEMP% is the user's own, and a
// program running there could swap the archive between check and extract.
// A non-elevated repair crosses no privilege boundary and uses %TEMP%.
func runtimeDownloadDir(tool string) (string, error) {
	if isProcessElevated() {
		return protectedStageDir("DrawSplay-download-")
	}
	return os.MkdirTemp("", "drawsplay-"+tool+"-*")
}

// downloadArchive downloads url into dir and checks its SHA-256.
func downloadArchive(dir, prefix, url, expectedSHA256 string) (string, error) {
	tmp, err := os.CreateTemp(dir, prefix+"-*.zip")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	d := download{URL: url, Allowed: githubURLAllowed, Timeout: 10 * time.Minute, Limit: maxRuntimeArchiveBytes}
	err = d.to(context.Background(), tmp)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(tmpPath)
		return "", err
	}
	if err := verifyFileSHA256(tmpPath, expectedSHA256); err != nil {
		os.Remove(tmpPath)
		return "", fmt.Errorf("download integrity verification failed: %w", err)
	}
	return tmpPath, nil
}
func extractZipSubset(zipPath, destRoot string, mapName func(name string) (rel string, ok bool)) error {
	defer os.Remove(zipPath)

	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer r.Close()

	extractedAny := false
	for _, f := range r.File {
		rel, ok := mapName(f.Name)
		if !ok {
			continue
		}
		target := filepath.Join(destRoot, filepath.FromSlash(rel))
		if !pathWithin(target, destRoot) {
			return errors.New("archive path traversal attempt blocked")
		}
		if err := extractFile(f, target); err != nil {
			return err
		}
		extractedAny = true
	}
	if !extractedAny {
		return errors.New("archive did not contain expected files")
	}
	return nil
}

func extractFile(f *zip.File, target string) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()

	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	out, err := os.Create(target)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, rc); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
