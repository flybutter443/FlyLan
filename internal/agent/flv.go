package agent

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Frame is one encoded H.264 access unit in Annex B form, ready for the RTP
// payloader. Keyframes carry SPS and PPS in front so a viewer can start on
// any of them.
type Frame struct {
	Data   []byte
	Key    bool
	Width  int
	Height int
	TS     int64 // FLV timestamp in ms: capture time relative to the first frame
}

var startCode = []byte{0, 0, 0, 1}

// FLVReader turns ffmpeg's FLV output into frames. FLV is used only because
// every tag is length-prefixed and holds exactly one frame.
type FLVReader struct {
	r        *bufio.Reader
	header   bool
	sps, pps [][]byte
	nalLen   int
	w, h     int
}

func NewFLVReader(r io.Reader) *FLVReader {
	return &FLVReader{r: bufio.NewReaderSize(r, 1<<20), nalLen: 4}
}

// Next returns the next video frame, skipping metadata tags.
func (f *FLVReader) Next() (*Frame, error) {
	if !f.header {
		var hdr [13]byte // 9-byte header + PreviousTagSize0
		if _, err := io.ReadFull(f.r, hdr[:]); err != nil {
			return nil, err
		}
		if string(hdr[:3]) != "FLV" {
			return nil, errors.New("not FLV output")
		}
		if skip := int(binary.BigEndian.Uint32(hdr[5:9])) - 9; skip > 0 {
			if _, err := f.r.Discard(skip); err != nil {
				return nil, err
			}
		}
		f.header = true
	}
	for {
		var th [11]byte
		if _, err := io.ReadFull(f.r, th[:]); err != nil {
			return nil, err
		}
		size := int(th[1])<<16 | int(th[2])<<8 | int(th[3])
		ts := int64(uint32(th[7])<<24 | uint32(th[4])<<16 | uint32(th[5])<<8 | uint32(th[6]))
		data := make([]byte, size+4) // tag body + PreviousTagSize
		if _, err := io.ReadFull(f.r, data); err != nil {
			return nil, err
		}
		data = data[:size]
		if th[0]&0x1f != 9 || len(data) < 5 {
			continue // audio / script data
		}
		if data[0]&0x0f != 7 {
			return nil, fmt.Errorf("unexpected FLV codec %d", data[0]&0x0f)
		}
		key := data[0]>>4 == 1
		switch data[1] {
		case 0: // AVCDecoderConfigurationRecord
			if err := f.parseConfig(data[5:]); err != nil {
				return nil, err
			}
		case 1:
			if fr := f.frame(data[5:], key); fr != nil {
				fr.TS = ts
				return fr, nil
			}
		}
	}
}

func (f *FLVReader) parseConfig(b []byte) error {
	if len(b) < 7 {
		return errors.New("short AVC config")
	}
	f.nalLen = int(b[4]&3) + 1
	f.sps, f.pps = nil, nil
	n := int(b[5] & 0x1f)
	p := 6
	read := func() ([]byte, error) {
		if p+2 > len(b) {
			return nil, errors.New("short AVC config")
		}
		l := int(binary.BigEndian.Uint16(b[p:]))
		p += 2
		if p+l > len(b) {
			return nil, errors.New("short AVC config")
		}
		v := append([]byte(nil), b[p:p+l]...)
		p += l
		return v, nil
	}
	for i := 0; i < n; i++ {
		v, err := read()
		if err != nil {
			return err
		}
		f.sps = append(f.sps, v)
	}
	if p >= len(b) {
		return errors.New("short AVC config")
	}
	n = int(b[p])
	p++
	for i := 0; i < n; i++ {
		v, err := read()
		if err != nil {
			return err
		}
		f.pps = append(f.pps, v)
	}
	if len(f.sps) > 0 {
		f.w, f.h = spsSize(f.sps[0])
	}
	return nil
}

func (f *FLVReader) frame(b []byte, key bool) *Frame {
	out := make([]byte, 0, len(b)+64)
	var nals [][]byte
	for len(b) >= f.nalLen {
		l := 0
		for i := 0; i < f.nalLen; i++ {
			l = l<<8 | int(b[i])
		}
		b = b[f.nalLen:]
		if l <= 0 || l > len(b) {
			break
		}
		nals = append(nals, b[:l])
		if b[0]&0x1f == 5 {
			key = true
		}
		b = b[l:]
	}
	if len(nals) == 0 {
		return nil
	}
	hasSPS := false
	for _, n := range nals {
		if n[0]&0x1f == 7 {
			hasSPS = true
		}
	}
	if key && !hasSPS {
		for _, s := range f.sps {
			out = append(append(out, startCode...), s...)
		}
		for _, s := range f.pps {
			out = append(append(out, startCode...), s...)
		}
	}
	for _, n := range nals {
		out = append(append(out, startCode...), n...)
	}
	return &Frame{Data: out, Key: key, Width: f.w, Height: f.h}
}

// spsSize reads the picture size from an SPS. Only used for the stats line,
// so any parse problem just yields 0×0.
func spsSize(sps []byte) (w, h int) {
	defer func() {
		if recover() != nil {
			w, h = 0, 0
		}
	}()
	br := &bitReader{b: unescapeRBSP(sps[1:])}
	profile := br.u(8)
	br.u(16) // constraint flags + level
	br.ue()  // sps id
	chroma := uint(1)
	if profile == 100 || profile == 110 || profile == 122 || profile == 244 || profile == 44 ||
		profile == 83 || profile == 86 || profile == 118 || profile == 128 || profile == 138 || profile == 139 || profile == 134 {
		chroma = br.ue()
		if chroma == 3 {
			br.u(1)
		}
		br.ue() // bit depth luma
		br.ue() // bit depth chroma
		br.u(1)
		if br.u(1) == 1 { // scaling matrix present
			for i := 0; i < map[bool]int{true: 12, false: 8}[chroma == 3]; i++ {
				if br.u(1) == 1 {
					size := 16
					if i >= 6 {
						size = 64
					}
					last, next := 8, 8
					for j := 0; j < size; j++ {
						if next != 0 {
							next = (last + br.se() + 256) % 256
						}
						if next != 0 {
							last = next
						}
					}
				}
			}
		}
	}
	br.ue() // log2 max frame num
	switch br.ue() {
	case 0:
		br.ue()
	case 1:
		br.u(1)
		br.se()
		br.se()
		n := br.ue()
		for i := uint(0); i < n; i++ {
			br.se()
		}
	}
	br.ue() // max ref frames
	br.u(1)
	wmb := br.ue() + 1
	hmu := br.ue() + 1
	frameMBsOnly := br.u(1)
	if frameMBsOnly == 0 {
		br.u(1)
	}
	br.u(1)
	w = int(wmb * 16)
	h = int((2 - frameMBsOnly) * hmu * 16)
	if br.u(1) == 1 { // cropping
		l, r, t, b := br.ue(), br.ue(), br.ue(), br.ue()
		cx, cy := uint(1), 2-frameMBsOnly
		if chroma == 1 {
			cx, cy = 2, 2*(2-frameMBsOnly)
		} else if chroma == 2 {
			cx = 2
		}
		w -= int((l + r) * cx)
		h -= int((t + b) * cy)
	}
	return w, h
}

func unescapeRBSP(b []byte) []byte {
	out := make([]byte, 0, len(b))
	zeros := 0
	for _, c := range b {
		if zeros >= 2 && c == 3 {
			zeros = 0
			continue
		}
		if c == 0 {
			zeros++
		} else {
			zeros = 0
		}
		out = append(out, c)
	}
	return out
}

type bitReader struct {
	b   []byte
	pos uint
}

func (r *bitReader) u(n int) uint {
	var v uint
	for i := 0; i < n; i++ {
		v = v<<1 | uint(r.b[r.pos/8]>>(7-r.pos%8))&1
		r.pos++
	}
	return v
}

func (r *bitReader) ue() uint {
	z := 0
	for r.u(1) == 0 {
		z++
	}
	return (1<<z - 1) + r.u(z)
}

func (r *bitReader) se() int {
	v := r.ue()
	if v&1 == 1 {
		return int(v+1) / 2
	}
	return -int(v / 2)
}
