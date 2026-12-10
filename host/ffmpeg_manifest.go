package main

// ffmpeg-manifest.json is published beside SHA256SUMS.txt on every DrawSplay
// release and signed with the same Ed25519 release key. It names the ffmpeg
// archives the release approves — per Windows architecture, in preference
// order — each with the SHA-256 the publisher's GitHub release reports for
// the archive. The release pipeline generates it by querying the gyan.dev
// and BtbN release APIs; the host only downloads and verifies it.
//
// The signature is the point: the archives' hashes are checked against the
// manifest, and the manifest against the release key, so a network attacker
// or a tampered release cannot steer the host at an arbitrary URL and hash
// pair. A manifest that is missing, unsigned or malformed is an error, never
// a reason to fall back to querying the publishers' APIs live — otherwise
// stripping the release assets would silently downgrade the host to the
// unsigned path. Users then put ffmpeg on PATH or update DrawSplay.

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

const (
	ffmpegManifestName     = "ffmpeg-manifest.json"
	ffmpegManifestSigName  = "ffmpeg-manifest.json.sig"
	maxFFmpegManifestBytes = 64 << 10
	// ffmpegManifestSchema is the layout version of ffmpeg-manifest.json.
	ffmpegManifestSchema = 1
)

// runtimeArchive is one ffmpeg build the release approves.
type runtimeArchive struct {
	Version string
	URL     string
	SHA256  string
	Source  string
}

// ffmpegEntry is one archive in ffmpeg-manifest.json.
type ffmpegEntry struct {
	Source  string `json:"source"`
	Version string `json:"version"`
	URL     string `json:"url"`
	SHA256  string `json:"sha256"`
}

// ffmpegManifest is the signed release asset: the ffmpeg archives the
// release approves, keyed by Windows architecture ("amd64", "arm64"), in
// preference order.
type ffmpegManifest struct {
	Schema int                      `json:"schema"`
	FFmpeg map[string][]ffmpegEntry `json:"ffmpeg"`
}

// fetchFFmpegManifest downloads the latest release's ffmpeg manifest and its
// signature and verifies both against the release checksum key.
func fetchFFmpegManifest(ctx context.Context, publicKeyHex string) (ffmpegManifest, error) {
	rel, err := fetchGitHubRelease(ctx, latestReleaseURL)
	if err != nil {
		return ffmpegManifest{}, err
	}
	manifestAsset, hasManifest := rel.asset(ffmpegManifestName)
	sigAsset, hasSig := rel.asset(ffmpegManifestSigName)
	if !hasManifest || !hasSig {
		return ffmpegManifest{}, fmt.Errorf("release %s does not publish %s; update DrawSplay or put ffmpeg on PATH", rel.Tag, ffmpegManifestName)
	}
	var data, sig bytes.Buffer
	for _, step := range []struct {
		asset githubAsset
		buf   *bytes.Buffer
		name  string
	}{
		{manifestAsset, &data, ffmpegManifestName},
		{sigAsset, &sig, ffmpegManifestSigName},
	} {
		d := download{URL: step.asset.URL, Allowed: githubURLAllowed, Timeout: 60 * time.Second, Limit: maxFFmpegManifestBytes}
		if err := d.to(ctx, step.buf); err != nil {
			return ffmpegManifest{}, fmt.Errorf("download %s: %w", step.name, err)
		}
	}
	if err := verifyReleaseChecksumSignature(publicKeyHex, data.Bytes(), sig.Bytes()); err != nil {
		return ffmpegManifest{}, fmt.Errorf("verify %s: %w", ffmpegManifestName, err)
	}
	return parseFFmpegManifest(data.Bytes())
}

// parseFFmpegManifest validates the manifest's structure: the known schema
// and, for every entry, a source and version name, a GitHub download URL
// and a 64-hex SHA-256. The signature already vouches for the bytes, but a
// malformed entry would otherwise fail later with a worse error.
func parseFFmpegManifest(data []byte) (ffmpegManifest, error) {
	var m ffmpegManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return ffmpegManifest{}, fmt.Errorf("parse %s: %w", ffmpegManifestName, err)
	}
	if m.Schema != ffmpegManifestSchema {
		return ffmpegManifest{}, fmt.Errorf("%s has schema %d, want %d", ffmpegManifestName, m.Schema, ffmpegManifestSchema)
	}
	total := 0
	for arch, entries := range m.FFmpeg {
		if len(entries) == 0 {
			return ffmpegManifest{}, fmt.Errorf("%s lists no Windows %s entries", ffmpegManifestName, arch)
		}
		for i, e := range entries {
			if strings.TrimSpace(e.Source) == "" || strings.TrimSpace(e.Version) == "" {
				return ffmpegManifest{}, fmt.Errorf("%s Windows %s entry %d has no source or version", ffmpegManifestName, arch, i)
			}
			if !strings.HasPrefix(e.URL, "https://github.com/") {
				return ffmpegManifest{}, fmt.Errorf("%s Windows %s entry has an unexpected URL %q", ffmpegManifestName, arch, e.URL)
			}
			digest := strings.ToLower(strings.TrimSpace(e.SHA256))
			if _, err := hex.DecodeString(digest); err != nil || len(digest) != 64 {
				return ffmpegManifest{}, fmt.Errorf("%s Windows %s entry has an invalid SHA-256", ffmpegManifestName, arch)
			}
			m.FFmpeg[arch][i].SHA256 = digest
			total++
		}
	}
	if total == 0 {
		return ffmpegManifest{}, fmt.Errorf("%s lists no entries", ffmpegManifestName)
	}
	return m, nil
}

// archivesFor returns the manifest's entries for one Windows architecture,
// in preference order.
func (m ffmpegManifest) archivesFor(arch string) ([]runtimeArchive, error) {
	entries, ok := m.FFmpeg[arch]
	if !ok || len(entries) == 0 {
		return nil, fmt.Errorf("the release manifest has no Windows %s entries; install ffmpeg yourself and put it on PATH", arch)
	}
	archives := make([]runtimeArchive, 0, len(entries))
	for _, e := range entries {
		archives = append(archives, runtimeArchive{Version: e.Version, URL: e.URL, SHA256: e.SHA256, Source: e.Source})
	}
	return archives, nil
}
