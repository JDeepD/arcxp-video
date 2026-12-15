package verifier

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// MP4Info summarizes a structurally valid ISO BMFF / MP4 / QuickTime file.
type MP4Info struct {
	MajorBrand       string   `json:"major_brand"`
	CompatibleBrands []string `json:"compatible_brands,omitempty"`
	TopLevel         []string `json:"top_level"`
	Tracks           int      `json:"tracks"`
	MdatBytes        int64    `json:"mdat_bytes"`
	Fragmented       bool     `json:"fragmented"`
}

// knownBrands are ISO BMFF major/compatible brands accepted as MP4 or QuickTime video.
var knownBrands = map[string]bool{
	"isom": true, "iso2": true, "iso3": true, "iso4": true, "iso5": true, "iso6": true,
	"iso7": true, "iso8": true, "iso9": true, "mp41": true, "mp42": true, "mp71": true,
	"avc1": true, "avc3": true, "hvc1": true, "hev1": true, "av01": true,
	"M4V ": true, "M4VH": true, "M4VP": true, "M4A ": true, "M4B ": true, "qt  ": true,
	"dash": true, "msdh": true, "msix": true, "cmfc": true, "cmf2": true,
	"3gp4": true, "3gp5": true, "3gp6": true, "3gp7": true, "3gp9": true,
	"3g2a": true, "3g2b": true, "3g2c": true, "mmp4": true, "MSNV": true,
	"NDAS": true, "NDSC": true, "NDSH": true, "NDSM": true, "NDSP": true, "NDSS": true,
	"NDXC": true, "NDXH": true, "NDXM": true, "NDXP": true, "NDXS": true,
	"f4v ": true, "f4p ": true, "XAVC": true, "CAEP": true, "caqv": true, "mp21": true,
}

// ErrNotMP4 wraps every structural validation failure.
var ErrNotMP4 = errors.New("invalid MP4 container")

const maxBoxes = 1 << 20

type boxHeader struct {
	typ        string
	size       int64 // total size including header
	headerSize int64
}

func readBoxHeader(r io.ReaderAt, off, end int64) (boxHeader, error) {
	remain := end - off
	if remain < 8 {
		return boxHeader{}, fmt.Errorf("%w: %d trailing byte(s) at offset %d are not a complete box header", ErrNotMP4, remain, off)
	}
	var hdr [16]byte
	if _, err := r.ReadAt(hdr[:8], off); err != nil {
		return boxHeader{}, fmt.Errorf("%w: read box header at %d: %v", ErrNotMP4, off, err)
	}
	size := int64(binary.BigEndian.Uint32(hdr[:4]))
	typ := string(hdr[4:8])
	for i := 4; i < 8; i++ {
		if hdr[i] < 0x20 || hdr[i] > 0x7e {
			return boxHeader{}, fmt.Errorf("%w: non-printable box type %q at offset %d (garbage or truncation)", ErrNotMP4, typ, off)
		}
	}
	h := boxHeader{typ: typ, size: size, headerSize: 8}
	switch size {
	case 0:
		h.size = remain // box extends to end of enclosing range
	case 1:
		if remain < 16 {
			return boxHeader{}, fmt.Errorf("%w: truncated 64-bit box header %q at offset %d", ErrNotMP4, typ, off)
		}
		if _, err := r.ReadAt(hdr[8:16], off+8); err != nil {
			return boxHeader{}, fmt.Errorf("%w: read largesize at %d: %v", ErrNotMP4, off, err)
		}
		large := binary.BigEndian.Uint64(hdr[8:16])
		if large > uint64(1<<62) {
			return boxHeader{}, fmt.Errorf("%w: absurd box size %d for %q at offset %d", ErrNotMP4, large, typ, off)
		}
		h.size = int64(large)
		h.headerSize = 16
	}
	if h.size < h.headerSize {
		return boxHeader{}, fmt.Errorf("%w: box %q at offset %d has invalid size %d", ErrNotMP4, typ, off, h.size)
	}
	if h.size > remain {
		return boxHeader{}, fmt.Errorf("%w: box %q at offset %d declares %d bytes but only %d remain (truncated)", ErrNotMP4, typ, off, h.size, remain)
	}
	return h, nil
}

// ValidateMP4 walks the top-level ISO BMFF boxes of r (size bytes) and checks:
//   - every box header is well-formed and box sizes sum exactly to EOF
//     (no truncation, no trailing garbage);
//   - an ftyp box with a known MP4/QuickTime brand precedes moov and mdat;
//   - a moov box whose children fill it exactly and include mvhd and >= 1 trak;
//   - at least one mdat box.
func ValidateMP4(r io.ReaderAt, size int64) (MP4Info, error) {
	var info MP4Info
	if size < 8 {
		return info, fmt.Errorf("%w: file too small (%d bytes)", ErrNotMP4, size)
	}
	var (
		off                      int64
		seenFtyp, seenMoov, mvhd bool
		seenMdat, moovBeforeFtyp bool
	)
	for n := 0; off < size; n++ {
		if n >= maxBoxes {
			return info, fmt.Errorf("%w: too many top-level boxes", ErrNotMP4)
		}
		h, err := readBoxHeader(r, off, size)
		if err != nil {
			return info, err
		}
		info.TopLevel = append(info.TopLevel, h.typ)
		payloadOff := off + h.headerSize
		payloadLen := h.size - h.headerSize
		switch h.typ {
		case "ftyp":
			if seenFtyp {
				return info, fmt.Errorf("%w: duplicate ftyp box at offset %d", ErrNotMP4, off)
			}
			if seenMoov || seenMdat {
				moovBeforeFtyp = true
			}
			seenFtyp = true
			if err := parseFtyp(r, payloadOff, payloadLen, &info); err != nil {
				return info, err
			}
		case "moov":
			if seenMoov {
				return info, fmt.Errorf("%w: duplicate moov box at offset %d", ErrNotMP4, off)
			}
			seenMoov = true
			tracks, hasMvhd, frag, err := parseMoov(r, payloadOff, payloadOff+payloadLen)
			if err != nil {
				return info, err
			}
			info.Tracks, mvhd = tracks, hasMvhd
			info.Fragmented = info.Fragmented || frag
		case "mdat":
			seenMdat = true
			info.MdatBytes += payloadLen
		case "moof":
			info.Fragmented = true
		}
		off += h.size
	}
	switch {
	case !seenFtyp:
		return info, fmt.Errorf("%w: missing ftyp box", ErrNotMP4)
	case moovBeforeFtyp:
		return info, fmt.Errorf("%w: ftyp must precede moov/mdat", ErrNotMP4)
	case !seenMoov:
		return info, fmt.Errorf("%w: missing moov box", ErrNotMP4)
	case !mvhd:
		return info, fmt.Errorf("%w: moov has no mvhd box", ErrNotMP4)
	case info.Tracks == 0:
		return info, fmt.Errorf("%w: moov has no trak boxes", ErrNotMP4)
	case !seenMdat:
		return info, fmt.Errorf("%w: missing mdat box", ErrNotMP4)
	}
	return info, nil
}

func parseFtyp(r io.ReaderAt, off, length int64, info *MP4Info) error {
	if length < 8 || (length-8)%4 != 0 || length > 4096 {
		return fmt.Errorf("%w: malformed ftyp payload (%d bytes)", ErrNotMP4, length)
	}
	buf := make([]byte, length)
	if _, err := r.ReadAt(buf, off); err != nil {
		return fmt.Errorf("%w: read ftyp: %v", ErrNotMP4, err)
	}
	info.MajorBrand = string(buf[:4])
	ok := knownBrands[info.MajorBrand]
	for i := int64(8); i+4 <= length; i += 4 {
		b := string(buf[i : i+4])
		if b == "\x00\x00\x00\x00" {
			continue
		}
		info.CompatibleBrands = append(info.CompatibleBrands, b)
		if knownBrands[b] {
			ok = true
		}
	}
	if !ok {
		return fmt.Errorf("%w: unrecognized ftyp brand %q (compatible %q)", ErrNotMP4, info.MajorBrand, info.CompatibleBrands)
	}
	return nil
}

func parseMoov(r io.ReaderAt, off, end int64) (tracks int, hasMvhd, fragmented bool, err error) {
	for n := 0; off < end; n++ {
		if n >= maxBoxes {
			return 0, false, false, fmt.Errorf("%w: too many moov children", ErrNotMP4)
		}
		h, err := readBoxHeader(r, off, end)
		if err != nil {
			return 0, false, false, fmt.Errorf("moov child: %w", err)
		}
		switch h.typ {
		case "mvhd":
			if h.size-h.headerSize < 4 {
				return 0, false, false, fmt.Errorf("%w: mvhd too small", ErrNotMP4)
			}
			hasMvhd = true
		case "trak":
			tracks++
		case "mvex":
			fragmented = true
		}
		off += h.size
	}
	return tracks, hasMvhd, fragmented, nil
}
