package livemoq

import (
	"bytes"
	"strings"

	"github.com/bluenviron/mediacommon/pkg/codecs/h264"
	"github.com/kerberos-io/agent/machinery/src/models"
)

var annexBStartCode = []byte{0x00, 0x00, 0x00, 0x01}

// H264NormalizationStats reports malformed duplication removed from an access unit.
type H264NormalizationStats struct {
	DuplicateIDRNALUs int
	// MalformedNALUs counts NAL units dropped because they are invalid H.264:
	// their forbidden_zero_bit was set, or they carry NAL type 0 (unspecified).
	// A looped source (e.g. a virtual RTSP camera replaying a file) can emit such
	// a garbage access unit at its loop splice.
	MalformedNALUs int
}

// EnsureAnnexB restores the start code stripped by the Agent capture queue.
func EnsureAnnexB(payload []byte) []byte {
	if hasAnnexBStartCode(payload) {
		return payload
	}

	framed := make([]byte, 0, len(annexBStartCode)+len(payload))
	framed = append(framed, annexBStartCode...)
	return append(framed, payload...)
}

// NormalizeH264AccessUnit removes delimiters and exact duplicate parameter-set
// or IDR NALUs that can confuse older MoQ splitters and decoders.
func NormalizeH264AccessUnit(payload []byte) ([]byte, error) {
	normalized, _, err := NormalizeH264AccessUnitWithStats(payload)
	return normalized, err
}

// NormalizeH264AccessUnitWithStats also reports exact duplicate IDR NALUs.
func NormalizeH264AccessUnitWithStats(payload []byte) ([]byte, H264NormalizationStats, error) {
	nalus, err := h264.AnnexBUnmarshal(EnsureAnnexB(payload))
	if err != nil {
		return nil, H264NormalizationStats{}, err
	}

	stats := H264NormalizationStats{}
	normalized := make([][]byte, 0, len(nalus))
	for _, nalu := range nalus {
		if len(nalu) == 0 || nalu[0]&0x1f == 9 {
			continue
		}
		// Drop NAL units whose forbidden_zero_bit (bit 7 of the header byte) is
		// set. Valid H.264 always clears it; when it is set the unit is malformed
		// — which a looped source can emit at its splice point — and forwarding it
		// makes a strict downstream decoder reject the whole access unit (and, in
		// the MoQ publisher, tear down the broadcast).
		if nalu[0]&0x80 != 0 {
			stats.MalformedNALUs++
			continue
		}
		naluType := nalu[0] & 0x1f
		// Drop NAL type 0 (unspecified): it is never valid coded video, and splice
		// garbage from a looped source can surface as it. Forwarding it makes a
		// strict downstream decoder reject the whole access unit.
		if naluType == 0 {
			stats.MalformedNALUs++
			continue
		}
		if naluType == 7 || naluType == 8 || naluType == 5 {
			duplicate := false
			for _, existing := range normalized {
				if bytes.Equal(existing, nalu) {
					duplicate = true
					break
				}
			}
			if duplicate {
				if naluType == 5 {
					stats.DuplicateIDRNALUs++
				}
				continue
			}
		}
		normalized = append(normalized, nalu)
	}

	result, err := h264.AnnexBMarshal(normalized)
	return result, stats, err
}

// BroadcastPath returns the relay path a quality tier is published on. Every
// tier gets its own broadcast so a viewer switches between the camera's main and
// sub stream by resubscribing to another path, without any control channel back
// to the Agent. The high tier keeps the historical ".../live.hang" path so
// existing viewers keep working; the low tier lives next to it on
// ".../live-low.hang".
func BroadcastPath(prefix string, deviceKey string, quality string) string {
	prefix = strings.Trim(prefix, "/")
	if prefix == "" {
		prefix = "devices"
	}
	name := "live.hang"
	if quality == models.StreamQualityLow {
		name = "live-low.hang"
	}
	return prefix + "/" + strings.Trim(deviceKey, "/") + "/" + name
}

// TimestampUs converts the capture presentation timestamp from milliseconds.
// CompositionTime must not be added: it is already represented in the PTS and
// is only used by muxers to derive DTS for streams containing B-frames.
func TimestampUs(presentationTimeMs int64) uint64 {
	if presentationTimeMs < 0 {
		return 0
	}
	return uint64(presentationTimeMs) * 1000
}

func hasAnnexBStartCode(payload []byte) bool {
	return len(payload) >= 4 && payload[0] == 0 && payload[1] == 0 &&
		((payload[2] == 0 && payload[3] == 1) || payload[2] == 1)
}
