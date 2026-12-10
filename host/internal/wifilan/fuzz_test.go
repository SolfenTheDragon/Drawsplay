package wifilan

// Fuzz targets for the Wi-Fi decoders a paired — or half-paired — tablet
// feeds the host. FuzzWiFiEnvelope (wire_test.go) covers header validation;
// these cover the whole record and the session-level payloads that ride
// inside it. Run one with:
//
//	go test -run=$^ -fuzz=FuzzFrameRoundTrip ./internal/wifilan
//
// The round-trip properties are the parsers' contract: whatever bytes decode
// successfully must re-encode to exactly those bytes, so a divergence is a
// wire-compatibility break, not just a missed error check.

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"testing"
)

// seedEnvelope builds a valid 36-byte record around payload.
func seedEnvelope(typ byte, epoch uint64, payload []byte) []byte {
	header := make([]byte, FrameHeaderSize)
	header[0] = typ
	binary.BigEndian.PutUint16(header[2:4], FrameHeaderSize)
	binary.BigEndian.PutUint32(header[4:8], uint32(len(payload)))
	binary.BigEndian.PutUint64(header[8:16], epoch)
	binary.BigEndian.PutUint32(header[16:20], 1)
	return append(header, payload...)
}

func FuzzFrameRoundTrip(f *testing.F) {
	raw, err := hex.DecodeString(inputFixture)
	if err != nil {
		f.Fatal(err)
	}
	f.Add(raw)
	f.Add(seedEnvelope(FrameHello, 0, []byte{1, 2, 3}))
	f.Add(seedEnvelope(FrameControl, 7, []byte("offer")))
	f.Add(make([]byte, FrameHeaderSize))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, data []byte) {
		header, body, err := NewFrameReader(bytes.NewReader(data)).ReadFrame(make([]byte, MaxAccessUnit))
		if err != nil {
			return
		}
		if uint32(len(body)) != header.PayloadLength {
			t.Fatalf("body is %d bytes, header claims %d", len(body), header.PayloadLength)
		}
		var out bytes.Buffer
		if err := NewFrameWriter(&out).WriteFrame(header, body); err != nil {
			t.Fatalf("re-encode: %v", err)
		}
		h2, b2, err := NewFrameReader(bytes.NewReader(out.Bytes())).ReadFrame(make([]byte, MaxAccessUnit))
		if err != nil {
			t.Fatalf("re-read: %v", err)
		}
		if h2 != header || !bytes.Equal(b2, body) {
			t.Fatal("round-tripped frame differs from the decoded one")
		}
	})
}

func FuzzSessionHello(f *testing.F) {
	var spki, nonce [32]byte
	spki[0], nonce[0] = 9, 8
	hello := SessionHello{
		MinMajor: 2, MaxMajor: 2, Role: SessionRoleTablet, CodecMask: 1,
		MaxWidth: 1920, MaxHeight: 1080, MaxFPS: 60, H264Level: 42,
		MaxAccessUnit: 64 * 1024, QueueBytes: 8 << 20, QueueSlots: 2, StatsVersion: 1,
		SPKI: spki, Nonce: nonce,
	}
	var wire [SessionHelloSize]byte
	if err := hello.Encode(wire[:]); err != nil {
		f.Fatal(err)
	}
	f.Add(wire[:])
	f.Add(make([]byte, SessionHelloSize))
	f.Add([]byte{SessionRoleTablet})
	f.Fuzz(func(t *testing.T, raw []byte) {
		// The role and SPKI come from the input itself, so the fuzzer
		// exercises field validation rather than stopping at the identity
		// checks.
		role := byte(0)
		var authSPKI [32]byte
		if len(raw) >= 64 {
			role = raw[4]
			copy(authSPKI[:], raw[32:64])
		}
		hello, err := DecodeSessionHello(raw, role, authSPKI)
		if err != nil {
			return
		}
		var out [SessionHelloSize]byte
		if err := hello.Encode(out[:]); err != nil {
			t.Fatalf("re-encode: %v", err)
		}
		if !bytes.Equal(out[:], raw) {
			t.Fatal("re-encoded hello differs from the bytes it decoded from")
		}
	})
}

func FuzzSessionOfferAttach(f *testing.F) {
	var id [16]byte
	id[0] = 1
	var ticket [32]byte
	ticket[0] = 2
	offer := SessionOffer{ID: id, Epoch: 7, Ticket: ticket}
	var control [56]byte
	if err := offer.Encode(control[:]); err != nil {
		f.Fatal(err)
	}
	var attach [52]byte
	if err := offer.EncodeAttach(attach[:]); err != nil {
		f.Fatal(err)
	}
	f.Add(control[:])
	f.Add(attach[:])
	f.Add(make([]byte, 56))
	f.Fuzz(func(t *testing.T, raw []byte) {
		if o, err := DecodeSessionOffer(raw, 7); err == nil {
			var out [56]byte
			if err := o.Encode(out[:]); err != nil {
				t.Fatalf("offer re-encode: %v", err)
			}
			if !bytes.Equal(out[:], raw) {
				t.Fatal("re-encoded offer differs from the bytes it decoded from")
			}
		}
		if o, err := DecodeVideoAttach(raw, 7); err == nil {
			var out [52]byte
			if err := o.EncodeAttach(out[:]); err != nil {
				t.Fatalf("attach re-encode: %v", err)
			}
			if !bytes.Equal(out[:], raw) {
				t.Fatal("re-encoded attach differs from the bytes it decoded from")
			}
		}
	})
}
