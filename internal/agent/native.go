package agent

import "strings"

const nativeSource = "dxgi_native"

// isNativeEncoder reports whether enc is an in-process Windows hardware MFT
// encoder (as opposed to an external ffmpeg encoder).
func isNativeEncoder(enc string) bool {
	return strings.HasPrefix(enc, "native_")
}

// classifyMFTEncoder maps a Windows Media Foundation hardware encoder's
// friendly name to a short FlyLan encoder identifier.
func classifyMFTEncoder(friendlyName string) string {
	n := strings.ToLower(friendlyName)
	switch {
	case strings.Contains(n, "nvidia") || strings.Contains(n, "nvenc"):
		return "native_nvenc"
	case strings.Contains(n, "amd") || strings.Contains(n, "amf") || strings.Contains(n, "radeon"):
		return "native_amf"
	case strings.Contains(n, "intel") || strings.Contains(n, "quick sync") || strings.Contains(n, "qsv"):
		return "native_qsv"
	default:
		return "native_mf"
	}
}

// nativeToFFmpegEncoder returns the preferred ffmpeg fallback encoder matching
// a native encoder name when runtime fallback to ffmpeg is triggered.
func nativeToFFmpegEncoder(enc string) string {
	switch enc {
	case "native_nvenc":
		return "h264_nvenc"
	case "native_amf":
		return "h264_amf"
	case "native_qsv":
		return "h264_mf"
	case "native_mf":
		return "h264_mf"
	default:
		return enc
	}
}

// calcOutputSize scales (srcW, srcH) down to at most maxW while preserving
// aspect ratio, producing even dimensions suitable for NV12 and H.264.
// It never upscales past srcW.
func calcOutputSize(srcW, srcH, maxW int) (int, int) {
	if srcW < 2 {
		srcW = 2
	}
	if srcH < 2 {
		srcH = 2
	}
	w := srcW
	if maxW > 0 && maxW < w {
		w = maxW
	}
	w &^= 1
	if w < 2 {
		w = 2
	}
	h := (srcH * w / srcW) &^ 1
	if h < 2 {
		h = 2
	}
	return w, h
}

func wantsNativeSource(sources []string) bool {
	if len(sources) == 0 {
		return true
	}
	for _, s := range sources {
		if s == nativeSource {
			return true
		}
	}
	return false
}
