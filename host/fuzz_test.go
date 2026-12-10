package main

// Fuzz targets for the wire parsers a peer, a tablet or an update feed
// controls. Run one with:
//
//	go test -run=$^ -fuzz=FuzzReadMuxFrame .
//
// The mux seeds are the shared protocol vectors (testdata/protocols);
// loadProtocolVectors needs a *testing.T, so the seed loader reads the file
// directly and quietly skips a missing checkout — the vectors have their own
// tests.

import (
	"bytes"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func FuzzReadMuxFrame(f *testing.F) {
	if data, err := os.ReadFile(filepath.Join("..", "testdata", "protocols", "mux-frames.vectors")); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			for _, field := range strings.Fields(line)[1:] {
				if wire, ok := strings.CutPrefix(field, "wire="); ok {
					if raw, err := hex.DecodeString(wire); err == nil {
						f.Add(raw)
					}
				}
			}
		}
	}
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		frame, err := readMuxFrame(bytes.NewReader(data))
		if err != nil {
			return
		}
		if uint64(len(frame.Payload)) > usbMuxMaxPayload {
			t.Fatalf("payload of %d bytes exceeds the %d byte cap", len(frame.Payload), usbMuxMaxPayload)
		}
		var out bytes.Buffer
		if err := writeMuxFrame(&out, frame); err != nil {
			t.Fatalf("re-encode: %v", err)
		}
		if want := data[:usbMuxHeaderSize+len(frame.Payload)]; !bytes.Equal(out.Bytes(), want) {
			t.Fatal("re-encoded frame differs from the bytes it decoded from")
		}
	})
}

func FuzzParseSHA256Sums(f *testing.F) {
	a := strings.Repeat("ab", 32)
	f.Add(a + "  DrawSplay.APK\n")
	f.Add(a + " *DrawSplay-linux.tar.gz\nnot a line\n\n  \n")
	// 64 characters that are not hex: parseSHA256Sums only checks shape;
	// callers compare digests, they do not re-parse them.
	f.Add(strings.Repeat("z", 64) + "  x\n")
	f.Fuzz(func(t *testing.T, text string) {
		for name, digest := range parseSHA256Sums(text) {
			if len(digest) != 64 {
				t.Fatalf("digest for %q is %d characters, want 64", name, len(digest))
			}
			if digest != strings.ToLower(digest) {
				t.Fatalf("digest %q for %q is not lowercase", digest, name)
			}
		}
	})
}
