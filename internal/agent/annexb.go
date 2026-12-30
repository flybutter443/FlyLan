package agent

// annexBParser normalizes H.264 Annex B output from hardware MFT encoders into
// self-contained WebRTC frames. It caches SPS and PPS NAL units (since some
// hardware MFTs omit them on subsequent keyframes), strips redundant AUD NALs,
// detects IDR keyframes, and guarantees every keyframe starts with SPS+PPS.
type annexBParser struct {
	sps [][]byte
	pps [][]byte
	w   int
	h   int
}

// SetSequenceHeader seeds cached SPS/PPS from an Annex B sequence header
// (e.g. MF_MT_MPEG_SEQUENCE_HEADER) if the MFT exposes one ahead of frame 0.
func (p *annexBParser) SetSequenceHeader(raw []byte) {
	for _, n := range splitAnnexB(raw) {
		p.recordParamSet(n)
	}
}

func (p *annexBParser) recordParamSet(nal []byte) {
	if len(nal) == 0 {
		return
	}
	switch nal[0] & 0x1f {
	case 7: // SPS
		cp := append([]byte(nil), nal...)
		p.sps = [][]byte{cp}
		if w, h := spsSize(cp); w > 0 && h > 0 {
			p.w, p.h = w, h
		}
	case 8: // PPS
		cp := append([]byte(nil), nal...)
		p.pps = [][]byte{cp}
	}
}

// Parse converts one raw Annex B access unit into a Frame ready for WebRTC.
// cleanPoint is the optional MFSampleExtension_CleanPoint hint from Media Foundation.
func (p *annexBParser) Parse(raw []byte, ts int64, cleanPoint bool) *Frame {
	nals := splitAnnexB(raw)
	if len(nals) == 0 {
		return nil
	}

	var kept [][]byte
	key := cleanPoint
	hasSPS, hasPPS := false, false
	for _, n := range nals {
		if len(n) == 0 {
			continue
		}
		typ := n[0] & 0x1f
		switch typ {
		case 9: // Access Unit Delimiter: strip to keep RTP payloads lean
			continue
		case 7:
			hasSPS = true
			p.recordParamSet(n)
		case 8:
			hasPPS = true
			p.recordParamSet(n)
		case 5: // IDR slice
			key = true
		}
		kept = append(kept, n)
	}
	if len(kept) == 0 {
		return nil
	}

	extra := 0
	if key && !hasSPS {
		for _, s := range p.sps {
			extra += 4 + len(s)
		}
	}
	if key && !hasPPS {
		for _, s := range p.pps {
			extra += 4 + len(s)
		}
	}
	total := extra
	for _, n := range kept {
		total += 4 + len(n)
	}

	out := make([]byte, 0, total)
	if key && !hasSPS {
		for _, s := range p.sps {
			out = append(out, startCode...)
			out = append(out, s...)
		}
	}
	if key && !hasPPS {
		for _, s := range p.pps {
			out = append(out, startCode...)
			out = append(out, s...)
		}
	}
	for _, n := range kept {
		out = append(out, startCode...)
		out = append(out, n...)
	}
	return &Frame{
		Data:   out,
		Key:    key,
		Width:  p.w,
		Height: p.h,
		TS:     ts,
	}
}

// splitAnnexB slices a raw H.264 Annex B byte stream into individual NAL units
// without their 3-byte (00 00 01) or 4-byte (00 00 00 01) start codes.
func splitAnnexB(b []byte) [][]byte {
	var nals [][]byte
	n := len(b)
	i := 0
	findStart := func(from int) (pos, scLen int) {
		for j := from; j+2 < n; j++ {
			if b[j] == 0 && b[j+1] == 0 {
				if b[j+2] == 1 {
					return j, 3
				}
				if j+3 < n && b[j+2] == 0 && b[j+3] == 1 {
					return j, 4
				}
			}
		}
		return -1, 0
	}

	pos, scLen := findStart(0)
	if pos < 0 {
		return nil
	}
	i = pos + scLen
	for i < n {
		next, nextLen := findStart(i)
		if next < 0 {
			end := n
			for end > i && b[end-1] == 0 {
				end--
			}
			if end > i {
				nals = append(nals, b[i:end])
			}
			break
		}
		end := next
		for end > i && b[end-1] == 0 {
			end--
		}
		if end > i {
			nals = append(nals, b[i:end])
		}
		i = next + nextLen
	}
	return nals
}
