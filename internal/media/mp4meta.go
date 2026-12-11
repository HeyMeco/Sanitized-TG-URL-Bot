package media

import (
	"encoding/binary"
	"math"
)

// VideoMeta holds dimensions and duration parsed from an in-memory MP4 container.
type VideoMeta struct {
	Width    int
	Height   int
	Duration int // Rounded to whole seconds.
}

// ParseMP4Meta extracts video Width, Height (respecting tkhd 90°/270° rotation
// matrices), and Duration directly from an in-memory MP4 byte slice.
// Returns zero values if the moov atom is missing or malformed.
func ParseMP4Meta(data []byte) VideoMeta {
	var meta VideoMeta
	moov := findBox(data, "moov")
	if moov == nil {
		return meta
	}

	if mvhd := findBox(moov, "mvhd"); mvhd != nil {
		meta.Duration = parseMVHDDuration(mvhd)
	}

	// Scan all trak boxes to locate the video track (hdlr handler_type == "vide").
	walkBoxes(moov, func(boxType string, payload []byte) bool {
		if boxType != "trak" {
			return true
		}
		if !isVideoTrack(payload) {
			return true
		}
		if tkhd := findBox(payload, "tkhd"); tkhd != nil {
			w, h := parseTKHDDimensions(tkhd)
			if w > 0 && h > 0 {
				meta.Width = w
				meta.Height = h
				return false // Found video track.
			}
		}
		return true
	})

	return meta
}

func walkBoxes(data []byte, fn func(boxType string, payload []byte) bool) {
	offset := 0
	for offset+8 <= len(data) {
		size32 := binary.BigEndian.Uint32(data[offset : offset+4])
		boxType := string(data[offset+4 : offset+8])
		headerSize := 8
		var size uint64
		switch size32 {
		case 0:
			size = uint64(len(data) - offset)
		case 1:
			if offset+16 > len(data) {
				return
			}
			size = binary.BigEndian.Uint64(data[offset+8 : offset+16])
			headerSize = 16
		default:
			size = uint64(size32)
		}
		if size < uint64(headerSize) || uint64(offset)+size > uint64(len(data)) {
			return
		}
		payload := data[offset+headerSize : offset+int(size)]
		if !fn(boxType, payload) {
			return
		}
		offset += int(size)
	}
}

func findBox(data []byte, target string) []byte {
	var found []byte
	walkBoxes(data, func(boxType string, payload []byte) bool {
		if boxType == target {
			found = payload
			return false
		}
		return true
	})
	return found
}

func isVideoTrack(trak []byte) bool {
	mdia := findBox(trak, "mdia")
	if mdia == nil {
		return false
	}
	hdlr := findBox(mdia, "hdlr")
	// FullBox (4 bytes version+flags) + pre_defined (4 bytes) + handler_type (4 bytes)
	if len(hdlr) < 12 {
		return false
	}
	return string(hdlr[8:12]) == "vide"
}

func parseMVHDDuration(mvhd []byte) int {
	if len(mvhd) < 4 {
		return 0
	}
	version := mvhd[0]
	var timescale uint32
	var duration uint64
	switch version {
	case 0:
		// version(1)+flags(3) + creation(4)+mod(4) + timescale(4)+duration(4) = 20 bytes
		if len(mvhd) < 20 {
			return 0
		}
		timescale = binary.BigEndian.Uint32(mvhd[12:16])
		duration = uint64(binary.BigEndian.Uint32(mvhd[16:20]))
	case 1:
		// version(1)+flags(3) + creation(8)+mod(8) + timescale(4)+duration(8) = 32 bytes
		if len(mvhd) < 32 {
			return 0
		}
		timescale = binary.BigEndian.Uint32(mvhd[20:24])
		duration = binary.BigEndian.Uint64(mvhd[24:32])
	default:
		return 0
	}
	if timescale == 0 {
		return 0
	}
	return int(math.Round(float64(duration) / float64(timescale)))
}

func parseTKHDDimensions(tkhd []byte) (int, int) {
	if len(tkhd) < 4 {
		return 0, 0
	}
	version := tkhd[0]
	var matrixOff, widthOff int
	switch version {
	case 0:
		// version(1)+flags(3)+creation(4)+mod(4)+trackID(4)+res(4)+dur(4)+res(8)+layer(2)+alt(2)+vol(2)+res(2) = 40
		// matrix = 36 bytes [40:76], width = [76:80], height = [80:84]
		matrixOff = 40
		widthOff = 76
	case 1:
		// creation(8)+mod(8)+trackID(4)+res(4)+dur(8)+res(8)+layer(2)+alt(2)+vol(2)+res(2) -> +12 bytes
		matrixOff = 52
		widthOff = 88
	default:
		return 0, 0
	}
	if len(tkhd) < widthOff+8 {
		return 0, 0
	}
	// Fixed-point 16.16 values.
	w := int(binary.BigEndian.Uint32(tkhd[widthOff:widthOff+4]) >> 16)
	h := int(binary.BigEndian.Uint32(tkhd[widthOff+4:widthOff+8]) >> 16)

	// Check 2x2 rotation submatrix (a, b, _, c, d) at matrixOff:
	// 90° or 270° rotation has a == 0 && d == 0 && b != 0 && c != 0.
	a := int32(binary.BigEndian.Uint32(tkhd[matrixOff : matrixOff+4]))
	b := int32(binary.BigEndian.Uint32(tkhd[matrixOff+4 : matrixOff+8]))
	c := int32(binary.BigEndian.Uint32(tkhd[matrixOff+12 : matrixOff+16]))
	d := int32(binary.BigEndian.Uint32(tkhd[matrixOff+16 : matrixOff+20]))
	if a == 0 && d == 0 && b != 0 && c != 0 {
		w, h = h, w
	}
	return w, h
}
