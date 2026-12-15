// Package testutil provides fixtures shared by package and CLI tests.
package testutil

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
)

// Box encodes one ISO BMFF box with a 32-bit size header.
func Box(typ string, payload ...[]byte) []byte {
	body := bytes.Join(payload, nil)
	out := make([]byte, 8, 8+len(body))
	binary.BigEndian.PutUint32(out[:4], uint32(8+len(body)))
	copy(out[4:8], typ)
	return append(out, body...)
}

// Ftyp builds an ftyp box with the given major and compatible brands.
func Ftyp(major string, compat ...string) []byte {
	p := []byte(major)
	p = append(p, 0, 0, 2, 0) // minor version
	for _, c := range compat {
		p = append(p, []byte(c)...)
	}
	return Box("ftyp", p)
}

// Moov builds a moov box with an mvhd and n trak boxes.
func Moov(tracks int) []byte {
	children := [][]byte{Box("mvhd", make([]byte, 100))}
	for i := 0; i < tracks; i++ {
		children = append(children, Box("trak", Box("tkhd", make([]byte, 84))))
	}
	return Box("moov", children...)
}

// MP4 returns a small structurally valid MP4 (ftyp + moov + mdat) whose mdat
// payload is filled deterministically from seed so different seeds hash differently.
func MP4(mdatBytes int, seed byte) []byte {
	payload := make([]byte, mdatBytes)
	for i := range payload {
		payload[i] = byte(i*31) ^ seed
	}
	return bytes.Join([][]byte{
		Ftyp("isom", "isom", "iso2", "mp41"),
		Moov(1),
		Box("mdat", payload),
	}, nil)
}

// JPEG returns a small valid JPEG image.
func JPEG() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 16, 9))
	img.Set(2, 2, color.RGBA{R: 200, G: 50, B: 20, A: 255})
	var buf bytes.Buffer
	_ = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 80})
	return buf.Bytes()
}

// VTT returns a tiny WebVTT subtitle file.
func VTT(text string) []byte {
	return []byte("WEBVTT\n\n00:00:00.000 --> 00:00:01.000\n" + text + "\n")
}
