package capture

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

// makeOggPage builds a well-framed Ogg page (RFC 3533) with lacing table.
func makeOggPage(flags byte, granule uint64, serial, seq uint32, payload []byte) []byte {
	return makeOggPageWithLacing(flags, granule, serial, seq, payload, false)
}

func makeOggPageWithLacing(flags byte, granule uint64, serial, seq uint32, payload []byte, unfinished bool) []byte {
	var lacing []byte
	rem := len(payload)
	if rem == 0 {
		lacing = []byte{0}
	} else {
		for rem >= 255 {
			lacing = append(lacing, 255)
			rem -= 255
		}
		if rem > 0 || !unfinished {
			lacing = append(lacing, byte(rem))
		}
	}
	raw := make([]byte, oggHeaderFixedLen+len(lacing)+len(payload))
	copy(raw[0:4], "OggS")
	raw[4] = 0 // version
	raw[5] = flags
	binary.LittleEndian.PutUint64(raw[6:14], granule)
	binary.LittleEndian.PutUint32(raw[14:18], serial)
	binary.LittleEndian.PutUint32(raw[18:22], seq)
	binary.LittleEndian.PutUint32(raw[22:26], 0x12345678) // CRC placeholder
	raw[26] = byte(len(lacing))
	copy(raw[oggHeaderFixedLen:], lacing)
	copy(raw[oggHeaderFixedLen+len(lacing):], payload)
	return raw
}

func opusHeadPayload() []byte {
	b := make([]byte, 19)
	copy(b[0:8], "OpusHead")
	b[8] = 1  // version
	b[9] = 1  // mono
	b[12] = 0 // 48000 Hz LE
	binary.LittleEndian.PutUint32(b[12:16], 48000)
	return b
}

func opusTagsPayload() []byte {
	b := make([]byte, 16)
	copy(b[0:8], "OpusTags")
	return b
}

func testOggHeaders(serial uint32) []byte {
	p0 := makeOggPage(OggFlagBOS, 0, serial, 0, opusHeadPayload())
	p1 := makeOggPage(0, 0, serial, 1, opusTagsPayload())
	return append(p0, p1...)
}

func testAudioPage(serial, seq uint32, mark byte, n int) []byte {
	return makeOggPage(0, uint64(seq)*960, serial, seq, bytes.Repeat([]byte{mark}, n))
}

func TestOggReaderValidOpusStream(t *testing.T) {
	const serial = 42
	var stream bytes.Buffer
	h := testOggHeaders(serial)
	stream.Write(h)
	p2 := testAudioPage(serial, 2, 'A', 120)
	p3 := makeOggPage(OggFlagEOS, 2880, serial, 3, bytes.Repeat([]byte{'B'}, 80))
	stream.Write(p2)
	stream.Write(p3)

	r := NewOggReader(&stream, MaxPageBytes)
	gotH, err := r.ReadHeaders()
	if err != nil {
		t.Fatalf("ReadHeaders: %v", err)
	}
	if !bytes.Equal(gotH, h) {
		t.Fatal("ReadHeaders bytes mismatch")
	}

	got2, err := r.ReadPage()
	if err != nil {
		t.Fatalf("ReadPage(2): %v", err)
	}
	if got2.Seq != 2 || got2.Serial != serial || got2.EOS() || !bytes.Equal(got2.Raw, p2) {
		t.Fatalf("page 2 mismatch: %+v", got2)
	}

	got3, err := r.ReadPage()
	if err != nil {
		t.Fatalf("ReadPage(3): %v", err)
	}
	if got3.Seq != 3 || !got3.EOS() || !bytes.Equal(got3.Raw, p3) {
		t.Fatalf("page 3 mismatch: %+v", got3)
	}

	if _, err := r.ReadPage(); !errors.Is(err, io.EOF) {
		t.Fatalf("after EOS: err = %v, want io.EOF", err)
	}
}

func TestOggReaderOpusTagsContinuationPage(t *testing.T) {
	const serial = 7
	var stream bytes.Buffer
	p0 := makeOggPage(OggFlagBOS, 0, serial, 0, opusHeadPayload())
	// OpusTags spanning into a continuation page (lacing ends in 255).
	tagsPart1 := append([]byte("OpusTags"), bytes.Repeat([]byte{'t'}, 255-8)...)
	p1 := makeOggPageWithLacing(0, 0, serial, 1, tagsPart1, true)
	p2 := makeOggPage(OggFlagContinuation, 0, serial, 2, []byte("more-tags"))
	p3 := testAudioPage(serial, 3, 'C', 64)

	stream.Write(p0)
	stream.Write(p1)
	stream.Write(p2)
	stream.Write(p3)

	r := NewOggReader(&stream, MaxPageBytes)
	hdr, err := r.ReadHeaders()
	if err != nil {
		t.Fatalf("ReadHeaders: %v", err)
	}
	if len(hdr) != len(p0)+len(p1)+len(p2) {
		t.Fatalf("header len = %d, want %d", len(hdr), len(p0)+len(p1)+len(p2))
	}
	got, err := r.ReadPage()
	if err != nil {
		t.Fatalf("ReadPage(3): %v", err)
	}
	if got.Seq != 3 || !bytes.Equal(got.Raw, p3) {
		t.Fatalf("audio page mismatch: seq=%d", got.Seq)
	}
}

func TestOggReaderRejectsMalformedStreamsAndCaps(t *testing.T) {
	const serial = 99

	t.Run("bad magic", func(t *testing.T) {
		b := testOggHeaders(serial)
		copy(b[0:4], "BadS")
		r := NewOggReader(bytes.NewReader(b), MaxPageBytes)
		if _, err := r.ReadHeaders(); !errors.Is(err, ErrBadStream) {
			t.Fatalf("got %v, want ErrBadStream", err)
		}
	})

	t.Run("bad version", func(t *testing.T) {
		b := testOggHeaders(serial)
		b[4] = 1
		r := NewOggReader(bytes.NewReader(b), MaxPageBytes)
		if _, err := r.ReadHeaders(); !errors.Is(err, ErrBadStream) {
			t.Fatalf("got %v, want ErrBadStream", err)
		}
	})

	t.Run("invalid header flags", func(t *testing.T) {
		b := testOggHeaders(serial)
		b[5] = OggFlagBOS | 0x80
		r := NewOggReader(bytes.NewReader(b), MaxPageBytes)
		if _, err := r.ReadHeaders(); !errors.Is(err, ErrBadStream) {
			t.Fatalf("got %v, want ErrBadStream", err)
		}
	})

	t.Run("missing BOS on first page", func(t *testing.T) {
		p0 := makeOggPage(0, 0, serial, 0, opusHeadPayload())
		r := NewOggReader(bytes.NewReader(p0), MaxPageBytes)
		if _, err := r.ReadHeaders(); !errors.Is(err, ErrBadStream) {
			t.Fatalf("got %v, want ErrBadStream", err)
		}
	})

	t.Run("missing OpusHead magic", func(t *testing.T) {
		p0 := makeOggPage(OggFlagBOS, 0, serial, 0, []byte("Vorbis!!"))
		r := NewOggReader(bytes.NewReader(p0), MaxPageBytes)
		if _, err := r.ReadHeaders(); !errors.Is(err, ErrBadStream) {
			t.Fatalf("got %v, want ErrBadStream", err)
		}
	})

	t.Run("missing OpusTags magic", func(t *testing.T) {
		p0 := makeOggPage(OggFlagBOS, 0, serial, 0, opusHeadPayload())
		p1 := makeOggPage(0, 0, serial, 1, []byte("NotTags!"))
		r := NewOggReader(bytes.NewReader(append(p0, p1...)), MaxPageBytes)
		if _, err := r.ReadHeaders(); !errors.Is(err, ErrBadStream) {
			t.Fatalf("got %v, want ErrBadStream", err)
		}
	})

	t.Run("changed bitstream serial", func(t *testing.T) {
		var buf bytes.Buffer
		buf.Write(testOggHeaders(serial))
		buf.Write(testAudioPage(serial+1, 2, 'X', 32))
		r := NewOggReader(&buf, MaxPageBytes)
		if _, err := r.ReadHeaders(); err != nil {
			t.Fatal(err)
		}
		if _, err := r.ReadPage(); !errors.Is(err, ErrBadStream) {
			t.Fatalf("got %v, want ErrBadStream", err)
		}
	})

	t.Run("non-monotonic sequence", func(t *testing.T) {
		var buf bytes.Buffer
		buf.Write(testOggHeaders(serial))
		buf.Write(testAudioPage(serial, 5, 'X', 32))
		r := NewOggReader(&buf, MaxPageBytes)
		if _, err := r.ReadHeaders(); err != nil {
			t.Fatal(err)
		}
		if _, err := r.ReadPage(); !errors.Is(err, ErrBadStream) {
			t.Fatalf("got %v, want ErrBadStream", err)
		}
	})

	t.Run("unexpected BOS on audio page", func(t *testing.T) {
		var buf bytes.Buffer
		buf.Write(testOggHeaders(serial))
		buf.Write(makeOggPage(OggFlagBOS, 960, serial, 2, []byte("audio")))
		r := NewOggReader(&buf, MaxPageBytes)
		if _, err := r.ReadHeaders(); err != nil {
			t.Fatal(err)
		}
		if _, err := r.ReadPage(); !errors.Is(err, ErrBadStream) {
			t.Fatalf("got %v, want ErrBadStream", err)
		}
	})

	t.Run("truncated page payload", func(t *testing.T) {
		var buf bytes.Buffer
		buf.Write(testOggHeaders(serial))
		p2 := testAudioPage(serial, 2, 'X', 100)
		buf.Write(p2[:len(p2)-10])
		r := NewOggReader(&buf, MaxPageBytes)
		if _, err := r.ReadHeaders(); err != nil {
			t.Fatal(err)
		}
		if _, err := r.ReadPage(); !errors.Is(err, ErrBadStream) {
			t.Fatalf("got %v, want ErrBadStream", err)
		}
	})

	t.Run("trailing data after EOS", func(t *testing.T) {
		var buf bytes.Buffer
		buf.Write(testOggHeaders(serial))
		buf.Write(makeOggPage(OggFlagEOS, 960, serial, 2, []byte("end")))
		buf.Write(makeOggPage(OggFlagBOS, 0, serial+1, 0, opusHeadPayload()))
		r := NewOggReader(&buf, MaxPageBytes)
		if _, err := r.ReadHeaders(); err != nil {
			t.Fatal(err)
		}
		if _, err := r.ReadPage(); err != nil {
			t.Fatal(err)
		}
		if _, err := r.ReadPage(); !errors.Is(err, ErrBadStream) {
			t.Fatalf("got %v, want ErrBadStream for trailing data after EOS", err)
		}
	})

	t.Run("page exceeds maxPage cap", func(t *testing.T) {
		var buf bytes.Buffer
		buf.Write(testOggHeaders(serial))
		buf.Write(testAudioPage(serial, 2, 'X', 500))
		r := NewOggReader(&buf, 200)
		if _, err := r.ReadHeaders(); err != nil {
			t.Fatal(err)
		}
		if _, err := r.ReadPage(); !errors.Is(err, ErrOverCap) {
			t.Fatalf("got %v, want ErrOverCap", err)
		}
	})

	t.Run("max RFC 3533 page size succeeds", func(t *testing.T) {
		var buf bytes.Buffer
		buf.Write(testOggHeaders(serial))
		// 255 segments of 255 bytes = 65025 payload + 27 + 255 = 65307 exact max.
		lacing := bytes.Repeat([]byte{255}, 255)
		payload := bytes.Repeat([]byte{'M'}, 255*255)
		raw := make([]byte, MaxPageBytes)
		copy(raw[0:4], "OggS")
		binary.LittleEndian.PutUint32(raw[14:18], serial)
		binary.LittleEndian.PutUint32(raw[18:22], 2)
		raw[26] = 255
		copy(raw[27:27+255], lacing)
		copy(raw[27+255:], payload)
		buf.Write(raw)

		r := NewOggReader(&buf, MaxPageBytes)
		if _, err := r.ReadHeaders(); err != nil {
			t.Fatal(err)
		}
		p, err := r.ReadPage()
		if err != nil {
			t.Fatalf("max-size page failed: %v", err)
		}
		if len(p.Raw) != MaxPageBytes {
			t.Fatalf("len = %d, want %d", len(p.Raw), MaxPageBytes)
		}
	})
}
