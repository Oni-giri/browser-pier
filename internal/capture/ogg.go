package capture

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Ogg page header type flags (RFC 3533 §6).
const (
	OggFlagContinuation byte = 0x01
	OggFlagBOS          byte = 0x02
	OggFlagEOS          byte = 0x04

	oggHeaderFixedLen = 27
	oggValidFlagsMask = OggFlagContinuation | OggFlagBOS | OggFlagEOS
)

// Caps on the untrusted audio stream from the browser container.
const (
	// MaxPageBytes is the RFC 3533 maximum size of a single Ogg page
	// (27-byte header + 255 lacing entries + 255*255 payload bytes).
	MaxPageBytes = 65307
	// MaxPerMinute caps bytes accepted per minute from one capture.
	MaxPerMinute = 4 << 20
	// MaxSegmentBytes caps one Ogg segment file (10 min at ~32 kbit/s is ~2.4 MiB).
	MaxSegmentBytes = 32 << 20
	// MaxCaptureBytes caps total bytes written across all segments of one capture.
	MaxCaptureBytes = 256 << 20
	// MaxSegmentsPerCapture caps how many segments a single capture may create.
	MaxSegmentsPerCapture = 200
	// maxOpusTagsContinuationPages bounds how many continuation pages the
	// OpusTags header packet may span.
	maxOpusTagsContinuationPages = 4
	// maxHeaderBytes caps the combined OpusHead + OpusTags header pages.
	maxHeaderBytes = 128 << 10
)

var (
	// ErrBadStream reports malformed Ogg/Opus framing or header sequence violations.
	ErrBadStream = errors.New("capture stream is not valid Ogg/Opus")
	// ErrOverCap reports a page, header, segment, rate, or capture cap breach.
	ErrOverCap = errors.New("capture stream exceeded cap")
)

var (
	oggMagic      = []byte("OggS")
	opusHeadMagic = []byte("OpusHead")
	opusTagsMagic = []byte("OpusTags")
)

// OggPage is one framed Ogg page validated without decoding audio.
type OggPage struct {
	Version    byte
	HeaderType byte
	Granule    uint64
	Serial     uint32
	Seq        uint32
	CRC        uint32
	Segments   []byte // lacing table
	Payload    []byte
	Raw        []byte // complete on-wire page bytes
}

// BOS reports whether the Beginning-Of-Stream flag is set.
func (p OggPage) BOS() bool { return p.HeaderType&OggFlagBOS != 0 }

// EOS reports whether the End-Of-Stream flag is set.
func (p OggPage) EOS() bool { return p.HeaderType&OggFlagEOS != 0 }

// Continuation reports whether the packet continuation flag is set.
func (p OggPage) Continuation() bool { return p.HeaderType&OggFlagContinuation != 0 }

// OggReader validates Ogg page framing and Opus header sequence on an
// untrusted byte stream without decoding audio.
type OggReader struct {
	r          io.Reader
	maxPage    int
	started    bool
	headersEnd bool
	seenEOS    bool
	serial     uint32
	nextSeq    uint32
}

// NewOggReader returns a validating Ogg/Opus page reader capping each page at
// maxPage bytes (clamped to MaxPageBytes if <= 0 or larger).
func NewOggReader(r io.Reader, maxPage int) *OggReader {
	if maxPage <= 0 || maxPage > MaxPageBytes {
		maxPage = MaxPageBytes
	}
	return &OggReader{r: r, maxPage: maxPage}
}

func unexpectedEOF(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("%w: %w", ErrBadStream, io.ErrUnexpectedEOF)
	}
	return err
}

// readRawPage reads and validates one Ogg page header, lacing table and exact payload.
func (o *OggReader) readRawPage() (OggPage, error) {
	var hdr [oggHeaderFixedLen]byte
	if _, err := io.ReadFull(o.r, hdr[:]); err != nil {
		if errors.Is(err, io.EOF) {
			return OggPage{}, io.EOF
		}
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return OggPage{}, fmt.Errorf("%w: truncated page header: %w", ErrBadStream, err)
		}
		return OggPage{}, err
	}
	if !bytes.Equal(hdr[0:4], oggMagic) {
		return OggPage{}, fmt.Errorf("%w: bad capture pattern", ErrBadStream)
	}
	version := hdr[4]
	if version != 0 {
		return OggPage{}, fmt.Errorf("%w: unsupported Ogg version %d", ErrBadStream, version)
	}
	headerType := hdr[5]
	if headerType&^oggValidFlagsMask != 0 {
		return OggPage{}, fmt.Errorf("%w: invalid header flags 0x%02x", ErrBadStream, headerType)
	}
	granule := binary.LittleEndian.Uint64(hdr[6:14])
	serial := binary.LittleEndian.Uint32(hdr[14:18])
	seq := binary.LittleEndian.Uint32(hdr[18:22])
	crc := binary.LittleEndian.Uint32(hdr[22:26])
	nSegs := int(hdr[26])

	headerLen := oggHeaderFixedLen + nSegs
	if headerLen > o.maxPage {
		return OggPage{}, fmt.Errorf("%w: page header %d bytes exceeds cap %d", ErrOverCap, headerLen, o.maxPage)
	}

	lacing := make([]byte, nSegs)
	if nSegs > 0 {
		if _, err := io.ReadFull(o.r, lacing); err != nil {
			return OggPage{}, unexpectedEOF(err)
		}
	}
	payloadLen := 0
	for _, seg := range lacing {
		payloadLen += int(seg)
	}
	totalLen := headerLen + payloadLen
	if totalLen > o.maxPage {
		return OggPage{}, fmt.Errorf("%w: page of %d bytes exceeds cap %d", ErrOverCap, totalLen, o.maxPage)
	}

	raw := make([]byte, totalLen)
	copy(raw[:oggHeaderFixedLen], hdr[:])
	copy(raw[oggHeaderFixedLen:headerLen], lacing)
	if payloadLen > 0 {
		if _, err := io.ReadFull(o.r, raw[headerLen:]); err != nil {
			return OggPage{}, unexpectedEOF(err)
		}
	}

	return OggPage{
		Version:    version,
		HeaderType: headerType,
		Granule:    granule,
		Serial:     serial,
		Seq:        seq,
		CRC:        crc,
		Segments:   raw[oggHeaderFixedLen:headerLen],
		Payload:    raw[headerLen:],
		Raw:        raw,
	}, nil
}

// ReadHeaders reads and validates the Opus identification header page (BOS,
// OpusHead) and comment header page (OpusTags, plus any continuation pages of
// the comment packet). Returns their concatenated raw Ogg bytes.
func (o *OggReader) ReadHeaders() ([]byte, error) {
	if o.started {
		return nil, fmt.Errorf("%w: headers already read", ErrBadStream)
	}

	// Page 0: BOS + OpusHead.
	p0, err := o.readRawPage()
	if err != nil {
		return nil, err
	}
	if !p0.BOS() || p0.Continuation() || p0.EOS() {
		return nil, fmt.Errorf("%w: first page flags 0x%02x must be BOS only", ErrBadStream, p0.HeaderType)
	}
	if p0.Seq != 0 {
		return nil, fmt.Errorf("%w: first page sequence %d, want 0", ErrBadStream, p0.Seq)
	}
	if !bytes.HasPrefix(p0.Payload, opusHeadMagic) {
		return nil, fmt.Errorf("%w: BOS page does not start with OpusHead", ErrBadStream)
	}
	o.started = true
	o.serial = p0.Serial
	o.nextSeq = 1

	out := append([]byte(nil), p0.Raw...)

	// Page 1: OpusTags (must not have BOS, same serial, seq 1).
	p1, err := o.readNextChecked()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%w: stream ended before OpusTags header", ErrBadStream)
		}
		return nil, err
	}
	if p1.Continuation() {
		return nil, fmt.Errorf("%w: OpusTags header page must not have continuation flag", ErrBadStream)
	}
	if !bytes.HasPrefix(p1.Payload, opusTagsMagic) {
		return nil, fmt.Errorf("%w: second header page does not start with OpusTags", ErrBadStream)
	}
	out = append(out, p1.Raw...)
	if len(out) > maxHeaderBytes {
		return nil, fmt.Errorf("%w: Ogg headers %d bytes exceed cap %d", ErrOverCap, len(out), maxHeaderBytes)
	}

	// If OpusTags packet spans continuation pages (last lacing entry == 255),
	// consume them as part of the header block.
	last := p1
	for cont := 0; len(last.Segments) > 0 && last.Segments[len(last.Segments)-1] == 255; cont++ {
		if cont >= maxOpusTagsContinuationPages {
			return nil, fmt.Errorf("%w: too many OpusTags continuation pages", ErrOverCap)
		}
		if last.EOS() {
			return nil, fmt.Errorf("%w: EOS on incomplete OpusTags header", ErrBadStream)
		}
		p, err := o.readNextChecked()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, fmt.Errorf("%w: stream ended mid-OpusTags header", ErrBadStream)
			}
			return nil, err
		}
		if !p.Continuation() {
			return nil, fmt.Errorf("%w: expected continuation flag on OpusTags page", ErrBadStream)
		}
		out = append(out, p.Raw...)
		if len(out) > maxHeaderBytes {
			return nil, fmt.Errorf("%w: Ogg headers %d bytes exceed cap %d", ErrOverCap, len(out), maxHeaderBytes)
		}
		last = p
	}
	if last.EOS() {
		return nil, fmt.Errorf("%w: stream ended in header pages with no audio", ErrBadStream)
	}
	o.headersEnd = true
	return out, nil
}

// ReadPage reads and validates the next audio Ogg page after ReadHeaders.
// Returns io.EOF cleanly after an EOS page or at a clean page boundary.
func (o *OggReader) ReadPage() (OggPage, error) {
	if !o.headersEnd {
		return OggPage{}, fmt.Errorf("%w: ReadHeaders must be called first", ErrBadStream)
	}
	if o.seenEOS {
		// Ensure no unexpected trailing/chained data follows EOS.
		var b [1]byte
		n, err := o.r.Read(b[:])
		if n > 0 {
			return OggPage{}, fmt.Errorf("%w: trailing data after EOS page", ErrBadStream)
		}
		if err == nil || errors.Is(err, io.EOF) {
			return OggPage{}, io.EOF
		}
		return OggPage{}, err
	}
	return o.readNextChecked()
}

func (o *OggReader) readNextChecked() (OggPage, error) {
	p, err := o.readRawPage()
	if err != nil {
		return OggPage{}, err
	}
	if p.BOS() {
		return OggPage{}, fmt.Errorf("%w: unexpected BOS flag on page %d", ErrBadStream, p.Seq)
	}
	if p.Serial != o.serial {
		return OggPage{}, fmt.Errorf("%w: bitstream serial changed from %d to %d", ErrBadStream, o.serial, p.Serial)
	}
	if p.Seq != o.nextSeq {
		return OggPage{}, fmt.Errorf("%w: page sequence %d, want %d", ErrBadStream, p.Seq, o.nextSeq)
	}
	o.nextSeq++
	if p.EOS() {
		o.seenEOS = true
	}
	return p, nil
}
