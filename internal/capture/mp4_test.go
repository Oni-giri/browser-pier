package capture

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

func makeMP4Box(typ string, payload []byte) []byte {
	b := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(b[0:4], uint32(len(b)))
	copy(b[4:8], typ)
	copy(b[8:], payload)
	return b
}

func makeMP4Box64(typ string, payload []byte) []byte {
	b := make([]byte, 16+len(payload))
	binary.BigEndian.PutUint32(b[0:4], 1)
	copy(b[4:8], typ)
	binary.BigEndian.PutUint64(b[8:16], uint64(len(b)))
	copy(b[16:], payload)
	return b
}

func testMP4Init() []byte {
	ftyp := makeMP4Box("ftyp", []byte("iso5\x00\x00\x00\x01iso5iso6mp41"))
	var moovPayload []byte
	moovPayload = append(moovPayload, makeMP4Box("mvhd", make([]byte, 24))...)
	moovPayload = append(moovPayload, makeMP4Box("trak", []byte("video-trak"))...)
	moovPayload = append(moovPayload, makeMP4Box("trak", []byte("audio-trak"))...)
	moovPayload = append(moovPayload, makeMP4Box("udta", []byte("meta"))...)
	moovPayload = append(moovPayload, makeMP4Box("mvex", []byte("trex"))...)
	moov := makeMP4Box("moov", moovPayload)
	return append(ftyp, moov...)
}

func testMP4Fragment(trafs int, mark byte, payloadLen int) []byte {
	var moofPayload []byte
	moofPayload = append(moofPayload, makeMP4Box("mfhd", make([]byte, 8))...)
	for i := 0; i < trafs; i++ {
		moofPayload = append(moofPayload, makeMP4Box("traf", []byte("tfhd-tfdt-trun"))...)
	}
	moof := makeMP4Box("moof", moofPayload)
	mdat := makeMP4Box("mdat", bytes.Repeat([]byte{mark}, payloadLen))
	return append(moof, mdat...)
}

func TestMP4ReaderValidTwoTrackStream(t *testing.T) {
	init := testMP4Init()
	frag1 := testMP4Fragment(1, 'V', 64)
	frag2 := testMP4Fragment(2, 'A', 48)
	skip := makeMP4Box("free", []byte("pad"))

	var stream bytes.Buffer
	stream.Write(init)
	stream.Write(skip)
	stream.Write(frag1)
	stream.Write(makeMP4Box("styp", []byte("msdh")))
	stream.Write(frag2)
	stream.Write(makeMP4Box("mfra", []byte("idx")))

	r := NewMP4Reader(&stream)
	gotInit, err := r.ReadInit()
	if err != nil {
		t.Fatalf("ReadInit: %v", err)
	}
	if !bytes.Equal(gotInit, init) {
		t.Fatalf("init mismatch: len=%d want=%d", len(gotInit), len(init))
	}

	got1, err := r.ReadFragment()
	if err != nil {
		t.Fatalf("ReadFragment(1): %v", err)
	}
	if !bytes.Equal(got1, frag1) {
		t.Fatal("fragment 1 mismatch")
	}

	got2, err := r.ReadFragment()
	if err != nil {
		t.Fatalf("ReadFragment(2): %v", err)
	}
	if !bytes.Equal(got2, frag2) {
		t.Fatal("fragment 2 mismatch")
	}

	if _, err := r.ReadFragment(); !errors.Is(err, io.EOF) {
		t.Fatalf("after trailing skippable box: err=%v, want io.EOF", err)
	}
}

func TestMP4ReaderSupports64BitBoxes(t *testing.T) {
	ftyp := makeMP4Box64("ftyp", []byte("iso5\x00\x00\x00\x01"))
	var moovPayload []byte
	moovPayload = append(moovPayload, makeMP4Box64("mvhd", make([]byte, 16))...)
	moovPayload = append(moovPayload, makeMP4Box("trak", []byte("v"))...)
	moovPayload = append(moovPayload, makeMP4Box64("trak", []byte("a"))...)
	moovPayload = append(moovPayload, makeMP4Box("mvex", []byte("m"))...)
	moov := makeMP4Box64("moov", moovPayload)

	var moofPayload []byte
	moofPayload = append(moofPayload, makeMP4Box("mfhd", make([]byte, 8))...)
	moofPayload = append(moofPayload, makeMP4Box64("traf", []byte("t"))...)
	moof := makeMP4Box64("moof", moofPayload)
	mdat := makeMP4Box64("mdat", []byte("payload"))

	var stream bytes.Buffer
	stream.Write(ftyp)
	stream.Write(moov)
	stream.Write(moof)
	stream.Write(mdat)

	r := NewMP4Reader(&stream)
	if _, err := r.ReadInit(); err != nil {
		t.Fatalf("ReadInit(64-bit): %v", err)
	}
	frag, err := r.ReadFragment()
	if err != nil {
		t.Fatalf("ReadFragment(64-bit): %v", err)
	}
	if !bytes.Equal(frag, append(moof, mdat...)) {
		t.Fatal("64-bit fragment mismatch")
	}
}

func TestMP4ReaderRejectsBadFramingTracksAndCaps(t *testing.T) {
	ftyp := makeMP4Box("ftyp", []byte("iso5"))

	t.Run("1 track rejected", func(t *testing.T) {
		var p []byte
		p = append(p, makeMP4Box("mvhd", make([]byte, 16))...)
		p = append(p, makeMP4Box("trak", []byte("only-one"))...)
		p = append(p, makeMP4Box("mvex", []byte("x"))...)
		r := NewMP4Reader(bytes.NewReader(append(ftyp, makeMP4Box("moov", p)...)))
		if _, err := r.ReadInit(); !errors.Is(err, ErrBadStream) {
			t.Fatalf("got %v, want ErrBadStream", err)
		}
	})

	t.Run("3 tracks rejected", func(t *testing.T) {
		var p []byte
		p = append(p, makeMP4Box("mvhd", make([]byte, 16))...)
		p = append(p, makeMP4Box("trak", []byte("1"))...)
		p = append(p, makeMP4Box("trak", []byte("2"))...)
		p = append(p, makeMP4Box("trak", []byte("3"))...)
		p = append(p, makeMP4Box("mvex", []byte("x"))...)
		r := NewMP4Reader(bytes.NewReader(append(ftyp, makeMP4Box("moov", p)...)))
		if _, err := r.ReadInit(); !errors.Is(err, ErrBadStream) {
			t.Fatalf("got %v, want ErrBadStream", err)
		}
	})

	t.Run("missing mvex rejected", func(t *testing.T) {
		var p []byte
		p = append(p, makeMP4Box("mvhd", make([]byte, 16))...)
		p = append(p, makeMP4Box("trak", []byte("1"))...)
		p = append(p, makeMP4Box("trak", []byte("2"))...)
		r := NewMP4Reader(bytes.NewReader(append(ftyp, makeMP4Box("moov", p)...)))
		if _, err := r.ReadInit(); !errors.Is(err, ErrBadStream) {
			t.Fatalf("got %v, want ErrBadStream", err)
		}
	})

	t.Run("0 trafs rejected", func(t *testing.T) {
		var stream bytes.Buffer
		stream.Write(testMP4Init())
		stream.Write(testMP4Fragment(0, 'x', 16))
		r := NewMP4Reader(&stream)
		if _, err := r.ReadInit(); err != nil {
			t.Fatal(err)
		}
		if _, err := r.ReadFragment(); !errors.Is(err, ErrBadStream) {
			t.Fatalf("got %v, want ErrBadStream", err)
		}
	})

	t.Run("3 trafs rejected", func(t *testing.T) {
		var stream bytes.Buffer
		stream.Write(testMP4Init())
		stream.Write(testMP4Fragment(3, 'x', 16))
		r := NewMP4Reader(&stream)
		if _, err := r.ReadInit(); err != nil {
			t.Fatal(err)
		}
		if _, err := r.ReadFragment(); !errors.Is(err, ErrBadStream) {
			t.Fatalf("got %v, want ErrBadStream", err)
		}
	})

	t.Run("moof missing mfhd rejected", func(t *testing.T) {
		var stream bytes.Buffer
		stream.Write(testMP4Init())
		stream.Write(makeMP4Box("moof", makeMP4Box("traf", []byte("t"))))
		stream.Write(makeMP4Box("mdat", []byte("d")))
		r := NewMP4Reader(&stream)
		if _, err := r.ReadInit(); err != nil {
			t.Fatal(err)
		}
		if _, err := r.ReadFragment(); !errors.Is(err, ErrBadStream) {
			t.Fatalf("got %v, want ErrBadStream", err)
		}
	})

	t.Run("moof without mdat rejected", func(t *testing.T) {
		var stream bytes.Buffer
		stream.Write(testMP4Init())
		var mp []byte
		mp = append(mp, makeMP4Box("mfhd", make([]byte, 8))...)
		mp = append(mp, makeMP4Box("traf", []byte("t"))...)
		stream.Write(makeMP4Box("moof", mp))
		stream.Write(makeMP4Box("free", []byte("not-mdat")))
		r := NewMP4Reader(&stream)
		if _, err := r.ReadInit(); err != nil {
			t.Fatal(err)
		}
		if _, err := r.ReadFragment(); !errors.Is(err, ErrBadStream) {
			t.Fatalf("got %v, want ErrBadStream", err)
		}
	})

	t.Run("oversized init rejected with ErrOverCap", func(t *testing.T) {
		r := NewMP4Reader(bytes.NewReader(testMP4Init()))
		r.maxInit = 64
		if _, err := r.ReadInit(); !errors.Is(err, ErrOverCap) {
			t.Fatalf("got %v, want ErrOverCap", err)
		}
	})

	t.Run("oversized moof rejected with ErrOverCap", func(t *testing.T) {
		var stream bytes.Buffer
		stream.Write(testMP4Init())
		stream.Write(testMP4Fragment(1, 'x', 16))
		r := NewMP4Reader(&stream)
		r.maxMoof = 24
		if _, err := r.ReadInit(); err != nil {
			t.Fatal(err)
		}
		if _, err := r.ReadFragment(); !errors.Is(err, ErrOverCap) {
			t.Fatalf("got %v, want ErrOverCap", err)
		}
	})

	t.Run("oversized fragment rejected with ErrOverCap", func(t *testing.T) {
		var stream bytes.Buffer
		stream.Write(testMP4Init())
		stream.Write(testMP4Fragment(1, 'x', 500))
		r := NewMP4Reader(&stream)
		r.maxFrag = 200
		if _, err := r.ReadInit(); err != nil {
			t.Fatal(err)
		}
		if _, err := r.ReadFragment(); !errors.Is(err, ErrOverCap) {
			t.Fatalf("got %v, want ErrOverCap", err)
		}
	})

	t.Run("truncated box rejected", func(t *testing.T) {
		init := testMP4Init()
		r := NewMP4Reader(bytes.NewReader(init[:len(init)-5]))
		if _, err := r.ReadInit(); !errors.Is(err, ErrBadStream) {
			t.Fatalf("got %v, want ErrBadStream", err)
		}
	})

	t.Run("truncated child box inside moov rejected", func(t *testing.T) {
		badChild := make([]byte, 12)
		binary.BigEndian.PutUint32(badChild[0:4], 100) // claims 100 bytes, only 12 present
		copy(badChild[4:8], "trak")
		r := NewMP4Reader(bytes.NewReader(append(ftyp, makeMP4Box("moov", badChild)...)))
		if _, err := r.ReadInit(); !errors.Is(err, ErrBadStream) {
			t.Fatalf("got %v, want ErrBadStream", err)
		}
	})

	t.Run("too many skipped boxes rejected", func(t *testing.T) {
		var stream bytes.Buffer
		stream.Write(testMP4Init())
		for i := 0; i < maxMP4Skipped+1; i++ {
			stream.Write(makeMP4Box("free", nil))
		}
		stream.Write(testMP4Fragment(1, 'x', 16))
		r := NewMP4Reader(&stream)
		if _, err := r.ReadInit(); err != nil {
			t.Fatal(err)
		}
		if _, err := r.ReadFragment(); !errors.Is(err, ErrBadStream) {
			t.Fatalf("got %v, want ErrBadStream", err)
		}
	})

	t.Run("garbage rejected", func(t *testing.T) {
		r := NewMP4Reader(bytes.NewReader([]byte("not an mp4 stream at all")))
		if _, err := r.ReadInit(); !errors.Is(err, ErrBadStream) {
			t.Fatalf("got %v, want ErrBadStream", err)
		}
	})

	t.Run("zero-size box rejected", func(t *testing.T) {
		raw := []byte{0, 0, 0, 0, 'f', 't', 'y', 'p', 'i', 's', 'o', '5'}
		r := NewMP4Reader(bytes.NewReader(raw))
		if _, err := r.ReadInit(); !errors.Is(err, ErrBadStream) {
			t.Fatalf("got %v, want ErrBadStream", err)
		}
	})

	t.Run("ReadFragment before ReadInit rejected", func(t *testing.T) {
		r := NewMP4Reader(bytes.NewReader(testMP4Fragment(1, 'x', 16)))
		if _, err := r.ReadFragment(); !errors.Is(err, ErrBadStream) {
			t.Fatalf("got %v, want ErrBadStream", err)
		}
	})
}
