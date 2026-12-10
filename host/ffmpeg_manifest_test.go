package main

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// ffmpegReleaseStub serves a fake latest release publishing
// ffmpeg-manifest.json and its signature. A nil Sig is signed with the test
// key; NoManifest and NoSig drop the respective asset from the release.
type ffmpegReleaseStub struct {
	Manifest   []byte
	Sig        []byte
	NoManifest bool
	NoSig      bool
}

func (s ffmpegReleaseStub) serve(t *testing.T) {
	t.Helper()
	if s.Sig == nil {
		privateKey := ed25519.NewKeyFromSeed([]byte(strings.Repeat("test-key-seed!", 3)[:ed25519.SeedSize]))
		s.Sig = ed25519.Sign(privateKey, s.Manifest)
	}
	mux := http.NewServeMux()
	var srv *httptest.Server
	mux.HandleFunc("/latest", func(w http.ResponseWriter, _ *http.Request) {
		assets := make([]githubAsset, 0, 2)
		if !s.NoManifest {
			assets = append(assets, githubAsset{Name: ffmpegManifestName, URL: srv.URL + "/manifest"})
		}
		if !s.NoSig {
			assets = append(assets, githubAsset{Name: ffmpegManifestSigName, URL: srv.URL + "/sig"})
		}
		_ = json.NewEncoder(w).Encode(githubRelease{Tag: "v1.2.3", Assets: assets})
	})
	mux.HandleFunc("/manifest", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(s.Manifest) })
	mux.HandleFunc("/sig", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(s.Sig) })
	srv = httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	oldURL, oldAllowed := latestReleaseURL, githubURLAllowed
	latestReleaseURL = srv.URL + "/latest"
	githubURLAllowed = func(u *url.URL) bool { return u.Host == strings.TrimPrefix(srv.URL, "http://") }
	t.Cleanup(func() { latestReleaseURL, githubURLAllowed = oldURL, oldAllowed })
}

func ffmpegTestManifestBytes() []byte {
	m := ffmpegManifest{Schema: 1, FFmpeg: map[string][]ffmpegEntry{
		"amd64": {
			{Source: "gyan.dev essentials", Version: "9.0.2", URL: "https://github.com/GyanD/codexffmpeg/releases/download/9.0.2/ffmpeg-9.0.2-essentials_build.zip", SHA256: strings.Repeat("ab", 32)},
			{Source: "BtbN win64", Version: "9.0", URL: "https://github.com/BtbN/FFmpeg-Builds/releases/download/latest/ffmpeg-n9.0-latest-win64-gpl-9.0.zip", SHA256: strings.Repeat("cd", 32)},
		},
		"arm64": {
			{Source: "BtbN winarm64", Version: "10.0", URL: "https://github.com/BtbN/FFmpeg-Builds/releases/download/latest/ffmpeg-n10.0-latest-winarm64-gpl-10.0.zip", SHA256: strings.Repeat("ef", 32)},
		},
	}}
	data, err := json.Marshal(m)
	if err != nil {
		panic(err)
	}
	return data
}

func TestFetchFFmpegManifest(t *testing.T) {
	ffmpegReleaseStub{Manifest: ffmpegTestManifestBytes()}.serve(t)
	m, err := fetchFFmpegManifest(context.Background(), testReleaseChecksumsPublicKeyHex())
	if err != nil {
		t.Fatal(err)
	}
	archives, err := m.archivesFor("amd64")
	if err != nil {
		t.Fatal(err)
	}
	if len(archives) != 2 || archives[0].Source != "gyan.dev essentials" || archives[1].Source != "BtbN win64" {
		t.Fatalf("amd64 archives not in manifest order: %+v", archives)
	}
	if archives[0].Version != "9.0.2" || archives[0].SHA256 != strings.Repeat("ab", 32) {
		t.Fatalf("amd64 first entry lost its fields: %+v", archives[0])
	}
	arm, err := m.archivesFor("arm64")
	if err != nil || len(arm) != 1 || arm[0].Version != "10.0" {
		t.Fatalf("arm64: %+v, %v", arm, err)
	}
	if _, err := m.archivesFor("386"); err == nil || !strings.Contains(err.Error(), "PATH") {
		t.Fatalf("unlisted arch must suggest PATH, got %v", err)
	}
}

func TestFetchFFmpegManifestForeignSignature(t *testing.T) {
	otherKey := ed25519.NewKeyFromSeed([]byte(strings.Repeat("other-key-seed!", 3)[:ed25519.SeedSize]))
	manifest := ffmpegTestManifestBytes()
	ffmpegReleaseStub{Manifest: manifest, Sig: ed25519.Sign(otherKey, manifest)}.serve(t)
	_, err := fetchFFmpegManifest(context.Background(), testReleaseChecksumsPublicKeyHex())
	if err == nil || !strings.Contains(err.Error(), "verify "+ffmpegManifestName) {
		t.Fatalf("foreign signature must be rejected, got %v", err)
	}
}

func TestFetchFFmpegManifestMissingAssets(t *testing.T) {
	for _, stub := range []ffmpegReleaseStub{
		{Manifest: ffmpegTestManifestBytes(), NoManifest: true},
		{Manifest: ffmpegTestManifestBytes(), NoSig: true},
	} {
		stub.serve(t)
		_, err := fetchFFmpegManifest(context.Background(), testReleaseChecksumsPublicKeyHex())
		if err == nil || !strings.Contains(err.Error(), "does not publish "+ffmpegManifestName) {
			t.Fatalf("stub %+v must fail on the missing asset, got %v", stub, err)
		}
	}
}

func TestFetchFFmpegManifestBadEntry(t *testing.T) {
	m := ffmpegManifest{Schema: 1, FFmpeg: map[string][]ffmpegEntry{
		"amd64": {{Source: "gyan.dev essentials", Version: "9.0.2", URL: "http://example.com/ffmpeg.zip", SHA256: strings.Repeat("ab", 32)}},
	}}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	ffmpegReleaseStub{Manifest: data}.serve(t)
	_, err = fetchFFmpegManifest(context.Background(), testReleaseChecksumsPublicKeyHex())
	if err == nil || !strings.Contains(err.Error(), "unexpected URL") {
		t.Fatalf("a signed manifest with a bad entry must fail parsing, got %v", err)
	}
}

func TestParseFFmpegManifestRejects(t *testing.T) {
	good := ffmpegManifest{Schema: 1, FFmpeg: map[string][]ffmpegEntry{
		"amd64": {{Source: "BtbN win64", Version: "9.0", URL: "https://github.com/BtbN/x.zip", SHA256: strings.Repeat("ab", 32)}},
	}}
	// Uppercase digests are normalized, not rejected.
	upper := ffmpegManifest{Schema: 1, FFmpeg: map[string][]ffmpegEntry{
		"amd64": {{Source: "BtbN win64", Version: "9.0", URL: "https://github.com/BtbN/x.zip", SHA256: strings.ToUpper(strings.Repeat("ab", 32))}},
	}}
	if m, err := parseFFmpegManifest(marshalManifestJSON(t, upper)); err != nil {
		t.Fatalf("uppercase digest rejected: %v", err)
	} else if m.FFmpeg["amd64"][0].SHA256 != strings.Repeat("ab", 32) {
		t.Fatalf("digest not normalized: %q", m.FFmpeg["amd64"][0].SHA256)
	}

	tests := []struct {
		name    string
		data    []byte
		wantErr string
	}{
		{"broken JSON", []byte("{not json"), "parse " + ffmpegManifestName},
		{"unknown schema", marshalManifestJSON(t, ffmpegManifest{Schema: 2, FFmpeg: good.FFmpeg}), "schema 2"},
		{"missing schema", marshalManifestJSON(t, ffmpegManifest{FFmpeg: good.FFmpeg}), "schema 0"},
		{"no arches", marshalManifestJSON(t, ffmpegManifest{Schema: 1}), "lists no entries"},
		{"empty arch list", marshalManifestJSON(t, ffmpegManifest{Schema: 1, FFmpeg: map[string][]ffmpegEntry{"amd64": {}}}), "lists no Windows amd64 entries"},
		{"no version", marshalManifestJSON(t, ffmpegManifest{Schema: 1, FFmpeg: map[string][]ffmpegEntry{
			"amd64": {{Source: "BtbN win64", URL: "https://github.com/BtbN/x.zip", SHA256: strings.Repeat("ab", 32)}},
		}}), "no source or version"},
		{"foreign URL", marshalManifestJSON(t, ffmpegManifest{Schema: 1, FFmpeg: map[string][]ffmpegEntry{
			"amd64": {{Source: "BtbN win64", Version: "9.0", URL: "http://example.com/x.zip", SHA256: strings.Repeat("ab", 32)}},
		}}), "unexpected URL"},
		{"short digest", marshalManifestJSON(t, ffmpegManifest{Schema: 1, FFmpeg: map[string][]ffmpegEntry{
			"amd64": {{Source: "BtbN win64", Version: "9.0", URL: "https://github.com/BtbN/x.zip", SHA256: "abcd"}},
		}}), "invalid SHA-256"},
		{"non-hex digest", marshalManifestJSON(t, ffmpegManifest{Schema: 1, FFmpeg: map[string][]ffmpegEntry{
			"amd64": {{Source: "BtbN win64", Version: "9.0", URL: "https://github.com/BtbN/x.zip", SHA256: strings.Repeat("zz", 32)}},
		}}), "invalid SHA-256"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parseFFmpegManifest(tt.data)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("want error containing %q, got %v", tt.wantErr, err)
			}
		})
	}
}

func marshalManifestJSON(t *testing.T, m ffmpegManifest) []byte {
	t.Helper()
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
