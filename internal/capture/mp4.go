package capture

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Caps on the untrusted two-track fragmented MP4 stream from the browser container.
const (
	MaxMP4InitBytes     = 256 << 10
	MaxMP4MoofBytes     = 256 << 10
	MaxMP4FragmentBytes = 4 << 20
	MaxMP4PerMinute     = 32 << 20
	MaxMP4SegmentBytes  = 64 << 20
	MaxMP4CaptureBytes  = 512 << 20

	maxMP4Skipped  = 8
	maxMP4Children = 64
)

// MP4Reader validates top-level ISO BMFF framing and container box structure
// (ftyp + moov with exactly 2 tracks, followed by moof + mdat fragments with
// mfhd + 1..2 trafs) on an untrusted stream without ever decoding media.
type MP4Reader struct {
	r        io.Reader
	maxInit  int64
	maxMoof  int64
	maxFrag  int64
	started  bool
	initRead bool
}

// NewMP4Reader returns a validating two-track fragmented MP4 reader with the
// standard init, moof, and fragment byte caps.
func NewMP4Reader(r io.Reader) *MP4Reader {
	return &MP4Reader{
		r:       r,
		maxInit: MaxMP4InitBytes,
		maxMoof: MaxMP4MoofBytes,
		maxFrag: MaxMP4FragmentBytes,
	}
}

func isSkippableMP4Box(typ string) bool {
	switch typ {
	case "free", "skip", "mfra", "sidx", "styp":
		return true
	}
	return false
}

func sanitizeBoxType(typ string) string {
	b := []byte(typ)
	for i, c := range b {
		if c < 0x20 || c > 0x7e {
			b[i] = '?'
		}
	}
	return string(b)
}

type mp4BoxHeader struct {
	typ  string
	raw  [16]byte
	head int
	size uint64
}

func readMP4Header(r io.Reader) (mp4BoxHeader, error) {
	var h mp4BoxHeader
	if _, err := io.ReadFull(r, h.raw[:8]); err != nil {
		if errors.Is(err, io.EOF) {
			return h, io.EOF
		}
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return h, fmt.Errorf("%w: truncated MP4 box header: %w", ErrBadStream, err)
		}
		return h, err
	}
	h.size = uint64(binary.BigEndian.Uint32(h.raw[:4]))
	h.typ = string(h.raw[4:8])
	h.head = 8
	if h.size == 1 {
		if _, err := io.ReadFull(r, h.raw[8:16]); err != nil {
			return h, unexpectedEOF(err)
		}
		h.size = binary.BigEndian.Uint64(h.raw[8:16])
		h.head = 16
	}
	return h, nil
}

// readMP4Body validates the box size against head and limit and reads the
// remaining box payload, returning the complete box (header included).
func readMP4Body(r io.Reader, h mp4BoxHeader, limit int64) ([]byte, error) {
	if h.size < uint64(h.head) { //nolint:gosec // h.head is 8 or 16
		return nil, fmt.Errorf("%w: MP4 box %q has invalid size %d", ErrBadStream, sanitizeBoxType(h.typ), h.size)
	}
	if limit < int64(h.head) || h.size > uint64(limit) { //nolint:gosec // limit >= h.head >= 8
		return nil, fmt.Errorf("%w: MP4 box %q of %d bytes exceeds cap %d", ErrOverCap, sanitizeBoxType(h.typ), h.size, limit)
	}
	box := make([]byte, int(h.size)) //nolint:gosec // bounded by limit above
	copy(box, h.raw[:h.head])
	if _, err := io.ReadFull(r, box[h.head:]); err != nil {
		return nil, unexpectedEOF(err)
	}
	return box, nil
}

// walkMP4Children walks direct child box headers (size + type only) inside a
// container box's payload, rejecting malformed, truncated, or excessive children.
func walkMP4Children(payload []byte) ([]string, error) {
	var types []string
	off := 0
	for off < len(payload) {
		if len(types) >= maxMP4Children {
			return nil, fmt.Errorf("%w: MP4 container exceeds %d child boxes", ErrBadStream, maxMP4Children)
		}
		rem := len(payload) - off
		if rem < 8 {
			return nil, fmt.Errorf("%w: truncated child box header (%d trailing bytes)", ErrBadStream, rem)
		}
		size := uint64(binary.BigEndian.Uint32(payload[off : off+4]))
		typ := string(payload[off+4 : off+8])
		head := uint64(8)
		if size == 1 {
			if rem < 16 {
				return nil, fmt.Errorf("%w: truncated 64-bit child box header", ErrBadStream)
			}
			size = binary.BigEndian.Uint64(payload[off+8 : off+16])
			head = 16
		}
		if size < head {
			return nil, fmt.Errorf("%w: child box %q has invalid size %d", ErrBadStream, sanitizeBoxType(typ), size)
		}
		if size > uint64(rem) { //nolint:gosec // rem >= 8 checked above
			return nil, fmt.Errorf("%w: child box %q size %d exceeds container (%d remaining)", ErrBadStream, sanitizeBoxType(typ), size, rem)
		}
		types = append(types, typ)
		off += int(size) //nolint:gosec // bounded by rem above
	}
	return types, nil
}

// ReadInit reads and validates the stream's initialization segment: ftyp
// followed by moov (allowing up to 8 skippable boxes between them). It checks
// moov's direct child headers and requires mvhd, mvex, and exactly 2 trak boxes.
func (m *MP4Reader) ReadInit() ([]byte, error) {
	if m.started {
		return nil, fmt.Errorf("%w: MP4 init already read", ErrBadStream)
	}
	m.started = true

	var out []byte
	want := "ftyp"
	for skipped := 0; ; skipped++ {
		if skipped > maxMP4Skipped {
			return nil, fmt.Errorf("%w: more than %d skippable boxes in a row", ErrBadStream, maxMP4Skipped)
		}
		h, err := readMP4Header(m.r)
		if err != nil {
			if errors.Is(err, io.EOF) && len(out) > 0 {
				return nil, fmt.Errorf("%w: stream ended before %s box", ErrBadStream, want)
			}
			return nil, err
		}
		switch {
		case h.typ == want:
			box, err := readMP4Body(m.r, h, m.maxInit-int64(len(out)))
			if err != nil {
				return nil, err
			}
			skipped = -1
			if want == "moov" {
				if err := validateMoov(box[h.head:]); err != nil {
					return nil, err
				}
				out = append(out, box...)
				m.initRead = true
				return out, nil
			}
			out = append(out, box...)
			want = "moov"
		case isSkippableMP4Box(h.typ) && want == "moov":
			if _, err := readMP4Body(m.r, h, m.maxInit-int64(len(out))); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("%w: %q where %s should be", ErrBadStream, sanitizeBoxType(h.typ), want)
		}
	}
}

func validateMoov(payload []byte) error {
	children, err := walkMP4Children(payload)
	if err != nil {
		return fmt.Errorf("%w: invalid moov: %w", ErrBadStream, err)
	}
	var traks, mvhds, mvexs int
	for _, typ := range children {
		switch typ {
		case "trak":
			traks++
		case "mvhd":
			mvhds++
		case "mvex":
			mvexs++
		}
	}
	if traks != 2 {
		return fmt.Errorf("%w: moov has %d trak boxes, want 2", ErrBadStream, traks)
	}
	if mvhds != 1 {
		return fmt.Errorf("%w: moov has %d mvhd boxes, want 1", ErrBadStream, mvhds)
	}
	if mvexs != 1 {
		return fmt.Errorf("%w: moov has %d mvex boxes, want 1", ErrBadStream, mvexs)
	}
	return nil
}

// ReadFragment reads and validates the next moof + mdat fragment (allowing up
// to 8 skippable boxes before moof). It validates moof's direct child headers,
// requiring exactly 1 mfhd box and 1..2 traf boxes, and enforces the fragment
// byte cap. Returns io.EOF cleanly at a fragment boundary.
func (m *MP4Reader) ReadFragment() ([]byte, error) {
	if !m.initRead {
		return nil, fmt.Errorf("%w: ReadInit must be called first", ErrBadStream)
	}
	for skipped := 0; ; skipped++ {
		h, err := readMP4Header(m.r)
		if err != nil {
			return nil, err
		}
		if isSkippableMP4Box(h.typ) {
			if skipped >= maxMP4Skipped {
				return nil, fmt.Errorf("%w: more than %d skippable boxes in a row", ErrBadStream, maxMP4Skipped)
			}
			if _, err := readMP4Body(m.r, h, min(m.maxFrag, m.maxMoof)); err != nil {
				return nil, err
			}
			continue
		}
		if h.typ != "moof" {
			return nil, fmt.Errorf("%w: %q where moof should be", ErrBadStream, sanitizeBoxType(h.typ))
		}
		moof, err := readMP4Body(m.r, h, min(m.maxFrag, m.maxMoof))
		if err != nil {
			return nil, err
		}
		if err := validateMoof(moof[h.head:]); err != nil {
			return nil, err
		}
		mh, err := readMP4Header(m.r)
		if err != nil {
			return nil, unexpectedEOF(err)
		}
		if mh.typ != "mdat" {
			return nil, fmt.Errorf("%w: %q where mdat should be", ErrBadStream, sanitizeBoxType(mh.typ))
		}
		mdat, err := readMP4Body(m.r, mh, m.maxFrag-int64(len(moof)))
		if err != nil {
			return nil, unexpectedEOF(err)
		}
		out := make([]byte, 0, len(moof)+len(mdat))
		out = append(out, moof...)
		out = append(out, mdat...)
		return out, nil
	}
}

func validateMoof(payload []byte) error {
	children, err := walkMP4Children(payload)
	if err != nil {
		return fmt.Errorf("%w: invalid moof: %w", ErrBadStream, err)
	}
	var mfhds, trafs int
	for _, typ := range children {
		switch typ {
		case "mfhd":
			mfhds++
		case "traf":
			trafs++
		}
	}
	if mfhds != 1 {
		return fmt.Errorf("%w: moof has %d mfhd boxes, want 1", ErrBadStream, mfhds)
	}
	if trafs < 1 || trafs > 2 {
		return fmt.Errorf("%w: moof has %d traf boxes, want 1 or 2", ErrBadStream, trafs)
	}
	return nil
}
