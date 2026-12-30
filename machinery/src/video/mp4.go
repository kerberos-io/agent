package video

import (
	"bufio"
	"bytes"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io/ioutil"
	"os"
	"strings"
	"time"

	"github.com/Eyevinn/mp4ff/avc"
	mp4ff "github.com/Eyevinn/mp4ff/mp4"
	"github.com/kerberos-io/agent/machinery/src/encryption"
	"github.com/kerberos-io/agent/machinery/src/models"
	"github.com/kerberos-io/agent/machinery/src/utils"
	log "github.com/sirupsen/logrus"
)

var LastPTS uint64 = 0 // Last PTS for the current segment

// MacEpochOffset is the number of seconds between Mac HFS epoch (1904-01-01)
// and Unix epoch (1970-01-01). QuickTime requires timestamps in Mac HFS format.
const MacEpochOffset uint64 = 2082844800

// FragmentDurationMs is the target duration for each fragment in milliseconds.
// Fragments will be flushed at the first keyframe after this duration has elapsed,
// resulting in ~3 second fragments (assuming a typical GOP interval).
const FragmentDurationMs = 3000

// SeamGapDivisor controls loop-seam detection. A keyframe is treated as an
// upstream loop/restart seam when it arrives in less than (smallest normal
// keyframe interval / SeamGapDivisor) — i.e. far sooner than the camera's
// tightest established keyframe cadence.
//
// The reference is the running *minimum* keyframe interval, NOT the immediately
// preceding one. Variable-GOP ("smart codec") cameras lengthen the GOP during
// static scenes and shorten it again on motion, so consecutive intervals differ
// wildly (e.g. 2000 ms then 500 ms). Comparing against the previous interval
// then flags every normal short GOP that happens to follow a long static GOP as
// a seam and drops healthy video. Comparing against the minimum cadence instead
// scales with any configured GOP size (0.5s, 1s, 2s, ...) yet never mistakes the
// camera's own normal cadence for a premature seam IDR.
const SeamGapDivisor = 2

type MP4 struct {
	// FileName is the name of the file
	FileName                string
	width                   int
	height                  int
	Segment                 *mp4ff.MediaSegment
	MultiTrackFragment      *mp4ff.Fragment
	TrackIDs                []uint32
	FileWriter              *os.File
	Writer                  *bufio.Writer
	SegmentCount            int
	SampleCount             int
	StartPTS                uint64
	VideoTotalDuration      uint64
	AudioTotalDuration      uint64
	AudioPTS                uint64
	Start                   bool
	SPSNALUs                [][]byte // SPS NALUs for H264
	PPSNALUs                [][]byte // PPS NALUs for H264
	VPSNALUs                [][]byte // VPS NALUs for H264
	FreeBoxSize             int64
	FragmentStartRawPTS     uint64            // Raw PTS for timing when to flush fragments
	FragmentStartDTS        uint64            // Accumulated VideoTotalDuration at fragment start (matches tfdt)
	MoofBoxes               int64             // Number of moof boxes in the file
	MoofBoxSizes            []int64           // Sizes of each moof box
	SegmentDurations        []uint64          // Duration of each segment in timescale units
	SegmentBaseDecTimes     []uint64          // Base decode time of each segment
	StartTime               uint64            // Start time of the MP4 file
	VideoTrackName          string            // Name of the video track
	VideoTrack              int               // Track ID for the video track
	AudioTrackName          string            // Name of the audio track
	AudioTrack              int               // Track ID for the audio track
	VideoFullSample         *mp4ff.FullSample // Full sample for video track
	AudioFullSample         *mp4ff.FullSample // Full sample for audio track
	LastAudioSampleDTS      uint64            // Last PTS for audio sample
	LastVideoSampleDTS      uint64            // Last PTS for video sample
	SampleType              string            // Type of the sample (e.g., "video", "audio", "subtitle")
	TotalKeyframesReceived  int               // Total keyframes received by AddSampleToTrack
	TotalKeyframesWritten   int               // Total keyframes written to trun boxes
	FragmentKeyframeCount   int               // Keyframes in the current fragment
	PendingSampleIsKeyframe bool              // Whether the pending video sample is a keyframe
	LastKeyframeRawPTS      uint64            // Raw PTS of the most recently seen keyframe (across fragments)
	LastKeyframeGapMs       uint64            // Interval (ms) between the two most recent keyframes (diagnostic only)
	MinKeyframeGapMs        uint64            // Smallest keyframe interval (ms) seen so far; the camera's tightest cadence and the reference for seam detection
	writtenSize             int64             // Bytes of whole segments in the file, the reserved space at the start included
	writtenSamples          int               // Video samples in those segments
	writtenAudioDuration    uint64            // Audio duration in those segments
	writeErr                error             // First failed write: the recording ends at the last whole segment
	gopBuffer               []bufferedSample  // Current, not-yet-committed GOP (video frames + interleaved audio), held so a loop-seam GOP can be dropped before it reaches the file
}

// bufferedSample is a single sample (video or audio) held in the current-GOP
// buffer until we know whether the GOP should be committed to the file or
// dropped as an upstream loop-seam artifact (see AddSampleToTrack).
type bufferedSample struct {
	trackID           uint32
	isKeyframe        bool
	data              []byte
	pts               uint64
	compositionOffset int64
}

// NewMP4 creates a new MP4 object.
// maxDurationSec is the maximum expected recording duration in seconds,
// used to calculate the free-box placeholder size for ftyp+moov+sidx.
func NewMP4(fileName string, spsNALUs [][]byte, ppsNALUs [][]byte, vpsNALUs [][]byte, maxDurationSec int64) *MP4 {

	// Calculate the placeholder size needed at the start of the file.
	// Components:
	//   ftyp:  ~32 bytes
	//   moov:  ~1500 bytes (mvhd + mvex + video trak + audio trak + UUID)
	//   sidx:  24 bytes fixed + 12 bytes per segment reference
	// Segments are ~FragmentDurationMs each, so:
	//   numSegments = ceil(maxDurationSec * 1000 / FragmentDurationMs) + 1 (safety margin)
	//   sidxSize    = 24 + 12 * numSegments
	baseSize := int64(2560) // ftyp + moov + extra headroom for large UUID signatures
	numSegments := int64(0)
	if maxDurationSec > 0 {
		// Use integer ceiling division to avoid underestimating the number of segments.
		numSegments = ((maxDurationSec*1000)+FragmentDurationMs-1)/FragmentDurationMs + 1
	}
	sidxSize := int64(24 + 12*numSegments)
	freeBoxSize := int(baseSize + sidxSize)
	free := mp4ff.NewFreeBox(make([]byte, freeBoxSize))

	// Create a writer
	ofd, err := os.Create(fileName)
	if err != nil {
	}

	// Create a buffered writer
	bufferedWriter := bufio.NewWriterSize(ofd, 64*1024) // 64KB buffer

	// Write the free box placeholder at the start of the file
	err = free.Encode(bufferedWriter)
	if err != nil {
	}

	return &MP4{
		FileName:    fileName,
		StartTime:   uint64(time.Now().Unix()),
		FreeBoxSize: int64(freeBoxSize) + 8, // payload + 8 byte box header
		writtenSize: int64(freeBoxSize) + 8,
		FileWriter:  ofd,
		Writer:      bufferedWriter,
		SPSNALUs:    spsNALUs,
		PPSNALUs:    ppsNALUs,
		VPSNALUs:    vpsNALUs,
	}
}

// SetWidth sets the width of the video
func (mp4 *MP4) SetWidth(width int) {
	// Set the width of the video
	mp4.width = width
}

// SetHeight sets the height of the video
func (mp4 *MP4) SetHeight(height int) {
	// Set the height of the video
	mp4.height = height
}

// AddVideoTrack
// Add a video track to the MP4 file
func (mp4 *MP4) AddVideoTrack(codec string) uint32 {
	nextTrack := uint32(len(mp4.TrackIDs) + 1)
	mp4.VideoTrack = int(nextTrack)
	mp4.TrackIDs = append(mp4.TrackIDs, nextTrack)
	mp4.VideoTrackName = codec
	return nextTrack
}

// AddAudioTrack
// Add an audio track to the MP4 file
func (mp4 *MP4) AddAudioTrack(codec string) uint32 {
	nextTrack := uint32(len(mp4.TrackIDs) + 1)
	mp4.AudioTrack = int(nextTrack)
	mp4.TrackIDs = append(mp4.TrackIDs, nextTrack)
	mp4.AudioTrackName = codec
	return nextTrack
}

func (mp4 *MP4) AddMediaSegment(segNr int) {
}

// updateVideoParameterSetsFromAnnexB inspects Annex B data to fill missing SPS/PPS/VPS.
func (mp4 *MP4) updateVideoParameterSetsFromAnnexB(data []byte) {
	if len(data) == 0 {
		return
	}

	needSPS := len(mp4.SPSNALUs) == 0
	needPPS := len(mp4.PPSNALUs) == 0
	needVPS := len(mp4.VPSNALUs) == 0
	if !(needSPS || needPPS || needVPS) {
		return
	}

	for _, nalu := range splitNALUs(data) {
		nalu = removeAnnexBStartCode(nalu)
		if len(nalu) == 0 {
			continue
		}

		switch mp4.VideoTrackName {
		case "H264", "AVC1":
			nalType := nalu[0] & 0x1F
			switch nalType {
			case 7: // SPS
				if needSPS {
					mp4.SPSNALUs = [][]byte{nalu}
					needSPS = false
					log.Warn("mp4.updateVideoParameterSetsFromAnnexB(): SPS recovered from in-band NALU")
				}
			case 8: // PPS
				if needPPS {
					mp4.PPSNALUs = [][]byte{nalu}
					needPPS = false
					log.Warn("mp4.updateVideoParameterSetsFromAnnexB(): PPS recovered from in-band NALU")
				}
			}
		case "H265", "HVC1":
			nalType := (nalu[0] >> 1) & 0x3F
			switch nalType {
			case 32: // VPS
				if needVPS {
					mp4.VPSNALUs = [][]byte{nalu}
					needVPS = false
					log.Warn("mp4.updateVideoParameterSetsFromAnnexB(): VPS recovered from in-band NALU")
				}
			case 33: // SPS
				if needSPS {
					mp4.SPSNALUs = [][]byte{nalu}
					needSPS = false
					log.Warn("mp4.updateVideoParameterSetsFromAnnexB(): SPS recovered from in-band NALU")
				}
			case 34: // PPS
				if needPPS {
					mp4.PPSNALUs = [][]byte{nalu}
					needPPS = false
					log.Warn("mp4.updateVideoParameterSetsFromAnnexB(): PPS recovered from in-band NALU")
				}
			}
		}
	}
}

// flushPendingVideoSample writes the pending video sample to the current fragment.
// If nextPTS is provided (non-zero), it calculates duration from the PTS difference.
// If nextPTS is 0 (e.g., at Close time), it uses the last known duration.
// Returns true if a sample was flushed, false if there was no pending sample.
func (mp4 *MP4) flushPendingVideoSample(nextPTS uint64) bool {
	if mp4.VideoFullSample == nil || mp4.MultiTrackFragment == nil {
		return false
	}

	var duration uint64
	if nextPTS > 0 && nextPTS > mp4.VideoFullSample.DecodeTime {
		duration = nextPTS - mp4.VideoFullSample.DecodeTime
	} else {
		// No valid nextPTS (Close case) or PTS went backwards (jitter/discontinuity)
		if nextPTS > 0 {
			log.WithFields(log.Fields{
				"component":                 "video/mp4",
				"event":                     "invalid_video_timestamp",
				"next_presentation_time_ms": nextPTS,
				"previous_decode_time_ms":   mp4.VideoFullSample.DecodeTime,
			}).Warn("Video timestamp moved backwards or produced zero duration")
		}
		duration = mp4.LastVideoSampleDTS
		if duration == 0 {
			duration = 33 // Default ~30fps frame duration
		}
	}

	mp4.LastVideoSampleDTS = duration
	mp4.VideoTotalDuration += duration
	mp4.VideoFullSample.DecodeTime = mp4.VideoTotalDuration - duration
	mp4.VideoFullSample.Sample.Dur = uint32(duration)

	isKF := mp4.PendingSampleIsKeyframe
	err := mp4.MultiTrackFragment.AddFullSampleToTrack(*mp4.VideoFullSample, uint32(mp4.VideoTrack))
	if err != nil {
		log.Error("mp4.flushPendingVideoSample(): error adding sample: " + err.Error())
	} else {
		mp4.SampleCount++
	}
	if isKF {
		mp4.TotalKeyframesWritten++
		mp4.FragmentKeyframeCount++
		log.WithFields(log.Fields{
			"component":               "video/mp4",
			"decode_time_ms":          mp4.VideoFullSample.DecodeTime,
			"duration_ms":             duration,
			"event":                   "keyframe_written",
			"fragment_keyframe_count": mp4.FragmentKeyframeCount,
			"sample_flags":            mp4.VideoFullSample.Sample.Flags,
			"total_keyframes_written": mp4.TotalKeyframesWritten,
		}).Debug("MP4 keyframe written")

	}

	mp4.VideoFullSample = nil
	mp4.PendingSampleIsKeyframe = false
	return true
}

// AverageFPS returns the average frame rate of the video samples actually
// committed to this recording.
func (mp4 *MP4) AverageFPS() float64 {
	if mp4.SampleCount == 0 || mp4.VideoTotalDuration == 0 {
		return 0
	}
	return float64(mp4.SampleCount) * 1000 / float64(mp4.VideoTotalDuration)
}

// AddSampleToTrack appends a sample to the given track.
//
// For video, pts is the decode timestamp (DTS, in milliseconds) and
// compositionOffset is the composition time offset (PTS - DTS, in milliseconds).
// The offset is non-zero only for streams that contain B-frames; it is written
// as the sample's signed composition time offset so the decoder presents frames
// in PTS order while the fragment timeline stays monotonic in DTS.
//
// For audio, pts is the sample timestamp and compositionOffset should be 0.
//
// Samples are not written straight through. Each video GOP is held in a small
// buffer (gopBuffer) until the next keyframe arrives, so a GOP belonging to an
// upstream source-loop / restart seam can be dropped before it ever reaches the
// file. When a source MP4 is looped through virtual-rtsp
// (ffmpeg `-stream_loop -1 -re`), the loop boundary leaves a truncated tail GOP
// whose first inter-frame is incomplete: software decoders conceal the missing
// macroblocks, but hardware decoders (macOS VideoToolbox) reject it with
// kVTVideoDecoderBadDataErr (-12909) and MSE players (Video.js / Chromium /
// Firefox) report media corruption, freezing playback at the seam (e.g. the
// ~10s mark in the original recordings). The seam IDR that follows is a clean
// random-access point, so dropping the truncated GOP lets playback continue
// seamlessly. Holding back at most one GOP only delays on-disk fragments; for
// any recording without a seam the finalized file is identical to the straight
// pass-through output (Close flushes the final buffered GOP).
func (mp4 *MP4) AddSampleToTrack(trackID uint32, isKeyframe bool, data []byte, pts uint64, compositionOffset int64) error {
	isVideoKeyframe := isKeyframe && trackID == uint32(mp4.VideoTrack)
	if !isVideoKeyframe {
		// Part of the current GOP window (P/B frame or interleaved audio): hold it
		// until the GOP is committed or dropped at the next video keyframe.
		mp4.gopBuffer = append(mp4.gopBuffer, bufferedSample{
			trackID:           trackID,
			isKeyframe:        isKeyframe,
			data:              data,
			pts:               pts,
			compositionOffset: compositionOffset,
		})
		return nil
	}

	// A video keyframe ends the GOP we have been buffering. Decide whether that
	// buffered GOP is genuine (commit it) or the truncated tail GOP at an upstream
	// loop/restart seam (drop it).
	//
	// A genuine loop/restart seam has TWO signatures that must BOTH hold; we never
	// drop a GOP on the interval alone, because variable-GOP ("smart codec")
	// cameras legitimately shorten the GOP on motion:
	//
	//  1. The new keyframe arrives much sooner than the camera's tightest normal
	//     cadence: gap*SeamGapDivisor < MinKeyframeGapMs (the running MINIMUM
	//     interval). Using the minimum — not the previous interval — means a
	//     normal short GOP that merely follows a long static GOP (2000 ms -> 500 ms)
	//     is NOT flagged, while a true premature restart still is.
	//  2. The GOP we just buffered is actually TRUNCATED — far shorter than a full
	//     GOP. A real seam cuts a GOP off mid-stream, leaving only a handful of
	//     frames; a healthy GOP (even a legitimately short one) is left intact and
	//     must be committed in full. We require the buffered tail to be under half
	//     the minimum normal GOP length to qualify as truncated.
	//
	// Deriving both thresholds from the observed cadence keeps detection correct
	// for any configured GOP size (0.5s, 1s, 2s, ...) and stops the heuristic from
	// discarding healthy video.
	seam := false
	if mp4.LastKeyframeRawPTS > 0 && pts > mp4.LastKeyframeRawPTS {
		gap := pts - mp4.LastKeyframeRawPTS
		bufferedVideo := mp4.bufferedVideoCount()
		// Frames a full GOP at the tightest normal cadence would contain.
		fullGopFrames := mp4.expectedGopFrames(gap)
		closeKeyframe := mp4.MinKeyframeGapMs > 0 && gap*SeamGapDivisor < mp4.MinKeyframeGapMs
		truncatedTail := fullGopFrames > 0 && bufferedVideo*2 < fullGopFrames
		if closeKeyframe && truncatedTail {
			seam = true
			log.WithFields(log.Fields{
				"buffered_video_frames":   bufferedVideo,
				"component":               "video/mp4",
				"event":                   "truncated_gop_dropped",
				"expected_gop_frames":     fullGopFrames,
				"keyframe_interval_ms":    gap,
				"minimum_keyframe_gap_ms": mp4.MinKeyframeGapMs,
			}).Warn("Dropping truncated GOP at premature keyframe")
		}
		mp4.LastKeyframeGapMs = gap
		if !seam && (mp4.MinKeyframeGapMs == 0 || gap < mp4.MinKeyframeGapMs) {
			mp4.MinKeyframeGapMs = gap
		}
	}
	mp4.LastKeyframeRawPTS = pts

	if seam {
		// Discard the truncated tail GOP; this keyframe is a clean restart point.
		mp4.gopBuffer = mp4.gopBuffer[:0]
	} else {
		// Genuine GOP boundary: commit the GOP we just finished buffering.
		mp4.commitBufferedGOP()
	}

	// Begin buffering the new GOP, starting with this keyframe.
	mp4.gopBuffer = append(mp4.gopBuffer, bufferedSample{
		trackID:           trackID,
		isKeyframe:        isKeyframe,
		data:              data,
		pts:               pts,
		compositionOffset: compositionOffset,
	})
	return nil
}

// bufferedVideoCount returns how many video-track samples are currently held in
// the GOP buffer (interleaved audio samples are ignored). It measures how
// complete the buffered GOP is, used to tell a truncated seam tail from a
// healthy — possibly legitimately short — GOP.
func (mp4 *MP4) bufferedVideoCount() uint64 {
	var n uint64
	for _, s := range mp4.gopBuffer {
		if s.trackID == uint32(mp4.VideoTrack) {
			n++
		}
	}
	return n
}

// expectedGopFrames estimates how many video frames a full GOP at the camera's
// tightest normal cadence (MinKeyframeGapMs) would contain, using the video
// frame interval inferred from the buffered GOP. gap is the current keyframe
// interval, used as a fallback frame-duration source. Returns 0 when there is
// not yet enough information to judge (so callers must not treat a GOP as
// truncated without a reliable estimate).
func (mp4 *MP4) expectedGopFrames(gap uint64) uint64 {
	cadence := mp4.MinKeyframeGapMs
	if cadence == 0 {
		return 0
	}
	frameDur := mp4.bufferedVideoFrameDuration()
	if frameDur == 0 {
		// Fall back to deriving a per-frame duration from the buffered tail across
		// the current interval; if that is unavailable too, we cannot estimate.
		if n := mp4.bufferedVideoCount(); n > 0 && gap > 0 {
			frameDur = gap / n
		}
	}
	if frameDur == 0 {
		return 0
	}
	return cadence / frameDur
}

// bufferedVideoFrameDuration returns the average per-frame duration (in PTS
// units) of the video samples currently buffered, derived from the PTS deltas
// between consecutive video frames. Returns 0 when fewer than two video frames
// are buffered.
func (mp4 *MP4) bufferedVideoFrameDuration() uint64 {
	var prev uint64
	havePrev := false
	var sum, count uint64
	for _, s := range mp4.gopBuffer {
		if s.trackID != uint32(mp4.VideoTrack) {
			continue
		}
		if havePrev && s.pts > prev {
			sum += s.pts - prev
			count++
		}
		prev = s.pts
		havePrev = true
	}
	if count == 0 {
		return 0
	}
	return sum / count
}

// commitBufferedGOP writes every sample currently held in gopBuffer to the file
// in arrival order, then clears the buffer. Committing in arrival order
// preserves the original audio/video interleave and lets commitSampleToTrack's
// pending-sample mechanism derive each sample's duration from the next one, so
// the on-disk result matches a straight pass-through.
func (mp4 *MP4) commitBufferedGOP() {
	if len(mp4.gopBuffer) == 0 {
		return
	}
	buffered := mp4.gopBuffer
	mp4.gopBuffer = nil // detach so commitSampleToTrack never observes a half-cleared buffer
	for _, s := range buffered {
		if err := mp4.commitSampleToTrack(s.trackID, s.isKeyframe, s.data, s.pts, s.compositionOffset); err != nil {
			log.Error("mp4.commitBufferedGOP(): " + err.Error())
		}
	}
}

// commitSampleToTrack appends a single buffered sample to the current fragment.
// It is the low-level writer behind AddSampleToTrack and is only ever invoked
// from commitBufferedGOP, after a GOP has been confirmed as non-seam.
func (mp4 *MP4) commitSampleToTrack(trackID uint32, isKeyframe bool, data []byte, pts uint64, compositionOffset int64) error {

	if isKeyframe && trackID == uint32(mp4.VideoTrack) {
		mp4.TotalKeyframesReceived++
		elapsedDbg := uint64(0)
		if mp4.Start {
			elapsedDbg = pts - mp4.FragmentStartRawPTS
		}
		log.WithFields(log.Fields{
			"component":                "video/mp4",
			"elapsed_ms":               elapsedDbg,
			"event":                    "keyframe_received",
			"fragment_keyframe_count":  mp4.FragmentKeyframeCount,
			"presentation_time_ms":     pts,
			"recording_started":        mp4.Start,
			"sample_bytes":             len(data),
			"segment_count":            mp4.SegmentCount,
			"total_keyframes_received": mp4.TotalKeyframesReceived,
		}).Debug("MP4 keyframe received")

	}

	if isKeyframe {

		// Determine whether to start a new fragment.
		// We only flush at a keyframe boundary once at least FragmentDurationMs
		// of content has been accumulated, resulting in ~3 second fragments.
		elapsed := uint64(0)
		if mp4.Start {
			elapsed = pts - mp4.FragmentStartRawPTS
		}
		shouldFlush := !mp4.Start || elapsed >= FragmentDurationMs

		if shouldFlush {
			// Write the previous segment to the file
			if mp4.Start {
				// IMPORTANT: Add any pending video sample to the current segment BEFORE flushing.
				// This ensures the segment contains all frames up to (but not including) this keyframe,
				// and the new segment will start cleanly with this keyframe.
				if trackID == uint32(mp4.VideoTrack) {
					mp4.flushPendingVideoSample(pts)
				}

				log.WithFields(log.Fields{
					"component":                "video/mp4",
					"event":                    "segment_flush_started",
					"fragment_keyframe_count":  mp4.FragmentKeyframeCount,
					"segment_count":            mp4.SegmentCount,
					"total_keyframes_received": mp4.TotalKeyframesReceived,
					"total_keyframes_written":  mp4.TotalKeyframesWritten,
				}).Debug("Flushing MP4 segment")

				// Track the segment's duration and base decode time for sidx.
				// Use accumulated VideoTotalDuration which matches the tfdt values
				// in the trun boxes, NOT raw PTS from the camera.
				mp4.writeSegment(mp4.VideoTotalDuration - mp4.FragmentStartDTS)
				// writeSegment is done with the segment. Do not keep a reference to it, or
				// the whole recording stays in memory until it is closed.
			}

			mp4.Start = true

			// Increment the segment count
			mp4.SegmentCount = mp4.SegmentCount + 1

			// Create a new media segment
			seg := mp4ff.NewMediaSegment()

			// Create a video fragment
			multiTrackFragment, err := mp4ff.CreateMultiTrackFragment(uint32(mp4.SegmentCount), mp4.TrackIDs)
			if err != nil {
				log.Error("mp4.AddSampleToTrack(): error creating multi track fragment: " + err.Error())
			}
			mp4.MultiTrackFragment = multiTrackFragment
			seg.AddFragment(multiTrackFragment)

			// Set to MP4 struct
			mp4.Segment = seg

			// Set the start PTS for the next segment
			mp4.StartPTS = pts
			mp4.FragmentStartRawPTS = pts
			mp4.FragmentStartDTS = mp4.VideoTotalDuration
			mp4.FragmentKeyframeCount = 0 // Reset keyframe counter for new fragment
		}
	}

	if mp4.Start {

		if trackID == uint32(mp4.VideoTrack) {
			mp4.updateVideoParameterSetsFromAnnexB(data)

			var lengthPrefixed []byte
			var err error
			switch mp4.VideoTrackName {
			case "H264", "AVC1": // Convert Annex B to length-prefixed NAL units if H264
				lengthPrefixed, err = annexBToLengthPrefixed(data)
			case "H265", "HVC1": // Convert H265 Annex B to length-prefixed NAL units
				lengthPrefixed, err = annexBToLengthPrefixed(data)
			}

			if err == nil {
				// Flush previous pending sample before storing the new one
				if mp4.VideoFullSample != nil {
					log.WithFields(log.Fields{
						"bytes":     len(lengthPrefixed),
						"component": "mp4",
						"event":     "video_sample_added",
						"keyframe":  isKeyframe,
						"pts":       pts,
						"track_id":  trackID,
					}).Trace("Adding MP4 video sample")
					mp4.flushPendingVideoSample(pts)
				}

				// Set the sample data
				var fullSample mp4ff.FullSample
				flags := uint32(33554432)
				if !isKeyframe {
					flags = uint32(16842752)
				}
				fullSample.DecodeTime = pts
				fullSample.Data = lengthPrefixed
				fullSample.Sample = mp4ff.Sample{
					Size:                  uint32(len(fullSample.Data)),
					Flags:                 flags,
					CompositionTimeOffset: int32(compositionOffset), // PTS-DTS, non-zero for B-frames
				}
				mp4.VideoFullSample = &fullSample
				mp4.PendingSampleIsKeyframe = isKeyframe
				mp4.SampleType = "video"
			}
		} else if trackID == uint32(mp4.AudioTrack) {
			if mp4.AudioFullSample != nil {
				SplitAACFrame(mp4.AudioFullSample.Data, func(started bool, aac []byte) {
					sampleToAdd := *mp4.AudioFullSample
					dts := pts - mp4.AudioFullSample.DecodeTime
					if pts < mp4.AudioFullSample.DecodeTime {
						//log.Printf("Warning: PTS %d is less than previous sample's DecodeTime %d, resetting AudioFullSample", pts, mp4.AudioFullSample.DecodeTime)
						dts = 1
					}
					if started {
						dts = 1
					}
					mp4.LastAudioSampleDTS = dts
					//fmt.Printf("Adding sample to track %d, PTS: %d, Duration: %d, size: %d\n", trackID, pts, dts, len(aac[7:]))
					mp4.AudioTotalDuration += dts
					mp4.AudioPTS += dts
					sampleToAdd.Data = aac[7:] // Remove the ADTS header (first 7 bytes)
					sampleToAdd.DecodeTime = mp4.AudioPTS - dts
					sampleToAdd.Sample.Dur = uint32(dts)
					sampleToAdd.Sample.Size = uint32(len(aac[7:]))
					err := mp4.MultiTrackFragment.AddFullSampleToTrack(sampleToAdd, trackID)
					if err != nil {
						log.WithError(err).WithFields(log.Fields{
							"component": "video/mp4",
							"event":     "audio_sample_write_failed",
							"track_id":  trackID,
						}).Error("Failed to add audio sample to MP4 track")
					}
				})
			}

			// Set the sample data
			//flags := uint32(33554432)
			var fullSample mp4ff.FullSample
			fullSample.DecodeTime = pts
			fullSample.Data = data
			fullSample.Sample = mp4ff.Sample{
				Size:                  uint32(len(fullSample.Data)),
				Flags:                 0,
				CompositionTimeOffset: 0, // No composition time offset for audio
			}
			mp4.AudioFullSample = &fullSample
			mp4.SampleType = "audio"
		}
	}

	return nil
}

// writeSegment writes the current segment to the file. A segment that does not
// fit, for example on a full disk, ends the recording at the one before it:
// half a segment, or a later one after a gap, would damage the file.
func (mp4 *MP4) writeSegment(duration uint64) {
	if mp4.writeErr != nil {
		return
	}
	size := int64(mp4.Segment.Size())
	err := mp4.Segment.Encode(mp4.Writer)
	if err == nil {
		// Only what reached the file counts, not what is still in the buffer.
		err = mp4.Writer.Flush()
	}
	if err != nil {
		mp4.writeErr = err
		log.Error("mp4.writeSegment(): recording ends early, could not write segment: " + err.Error())
		return
	}
	mp4.writtenSize += size
	mp4.writtenSamples = mp4.SampleCount
	mp4.writtenAudioDuration = mp4.AudioTotalDuration
	mp4.MoofBoxes++
	mp4.MoofBoxSizes = append(mp4.MoofBoxSizes, size)
	mp4.SegmentDurations = append(mp4.SegmentDurations, duration)
	mp4.SegmentBaseDecTimes = append(mp4.SegmentBaseDecTimes, mp4.FragmentStartDTS)
}

// keepWrittenSegments cuts the file and its totals back to the segments that
// were written whole, so the length in the header is what is in the file.
func (mp4 *MP4) keepWrittenSegments() {
	if err := mp4.FileWriter.Truncate(mp4.writtenSize); err != nil {
		log.Error("mp4.keepWrittenSegments(): could not remove the incomplete segment: " + err.Error())
	}
	mp4.Writer.Reset(mp4.FileWriter)
	mp4.VideoTotalDuration = 0
	for _, duration := range mp4.SegmentDurations {
		mp4.VideoTotalDuration += duration
	}
	mp4.AudioTotalDuration = mp4.writtenAudioDuration
	mp4.SampleCount = mp4.writtenSamples
	log.WithFields(log.Fields{
		"component":   "video/mp4",
		"duration_ms": mp4.VideoTotalDuration,
		"event":       "recording_cut_short",
	}).Warn("MP4 recording is shorter than recorded: storage is full")
}

func (mp4 *MP4) Close(config *models.Config) {

	// Commit the final buffered GOP held back for seam detection. The last GOP of
	// a recording is never a loop seam, so it must always be written out.
	mp4.commitBufferedGOP()

	log.WithFields(log.Fields{
		"component":                "video/mp4",
		"event":                    "recording_keyframe_summary",
		"fragment_keyframe_count":  mp4.FragmentKeyframeCount,
		"segment_count":            mp4.SegmentCount,
		"total_keyframes_received": mp4.TotalKeyframesReceived,
		"total_keyframes_written":  mp4.TotalKeyframesWritten,
	}).Info("MP4 recording keyframe summary")

	if mp4.VideoTotalDuration == 0 && mp4.AudioTotalDuration == 0 {
		log.Error("mp4.Close(): no video or audio samples added, removing empty MP4 file")
		mp4.Writer.Flush()
		_ = mp4.FileWriter.Sync()
		_ = mp4.FileWriter.Close()
		_ = os.Remove(mp4.FileName)
		return
	}

	// Add final pending samples before closing
	if mp4.Segment != nil {
		// Add final video sample if pending (pass 0 as nextPTS to use last known duration)
		mp4.flushPendingVideoSample(0)

		// Add final audio sample if pending
		if mp4.AudioFullSample != nil && mp4.AudioTrack > 0 {
			SplitAACFrame(mp4.AudioFullSample.Data, func(started bool, aac []byte) {
				sampleToAdd := *mp4.AudioFullSample
				dts := mp4.LastAudioSampleDTS
				if dts == 0 {
					dts = 1024 // Default AAC frame duration
				}
				mp4.AudioTotalDuration += dts
				mp4.AudioPTS += dts
				sampleToAdd.Data = aac[7:]
				sampleToAdd.DecodeTime = mp4.AudioPTS - dts
				sampleToAdd.Sample.Dur = uint32(dts)
				sampleToAdd.Sample.Size = uint32(len(aac[7:]))
				err := mp4.MultiTrackFragment.AddFullSampleToTrack(sampleToAdd, uint32(mp4.AudioTrack))
				if err != nil {
					log.Error("mp4.Close(): error adding final audio sample: " + err.Error())
				}
			})
			mp4.AudioFullSample = nil
		}
	}

	// Encode the last segment
	if mp4.Segment != nil {
		// Track the last segment's size, duration and base decode time.
		// Use accumulated VideoTotalDuration which matches tfdt values.
		lastSegDuration := mp4.VideoTotalDuration - mp4.FragmentStartDTS
		if lastSegDuration == 0 {
			lastSegDuration = mp4.LastVideoSampleDTS
		}
		mp4.writeSegment(lastSegDuration)
	}

	if mp4.writeErr != nil {
		if len(mp4.SegmentDurations) == 0 {
			log.Error("mp4.Close(): nothing could be written, removing the MP4 file: " + mp4.writeErr.Error())
			mp4.VideoTotalDuration, mp4.AudioTotalDuration, mp4.SampleCount = 0, 0, 0
			_ = mp4.FileWriter.Close()
			_ = os.Remove(mp4.FileName)
			return
		}
		mp4.keepWrittenSegments()
	}

	mp4.Writer.Flush()
	// Ensure all segment data is on disk before we overwrite the placeholder at offset 0.
	if err := mp4.FileWriter.Sync(); err != nil {
		log.Error("mp4.Close(): error syncing file: " + err.Error())
	}

	// Now we have all the moof and mdat boxes written to the file.
	// We build the ftyp + moov init segment and write it at the start,
	// overwriting the free box placeholder we reserved in NewMP4.
	init := mp4ff.NewMP4Init()

	// Create a new ftyp box
	majorBrand := "isom"
	minorVersion := uint32(512)
	compatibleBrands := []string{"iso2", "avc1", "hvc1", "mp41"}
	ftyp := mp4ff.NewFtyp(majorBrand, minorVersion, compatibleBrands)
	init.AddChild(ftyp)

	// Create a new moov box
	moov := mp4ff.NewMoovBox()
	init.AddChild(moov)

	// Compute the actual video duration by summing segment durations.
	// This must exactly match the sum of sample durations in the trun boxes
	// that were written to the file, ensuring QuickTime (which strictly trusts
	// header durations) displays the correct value.
	var actualVideoDuration uint64
	for _, d := range mp4.SegmentDurations {
		actualVideoDuration += d
	}
	if actualVideoDuration != mp4.VideoTotalDuration {
		log.WithFields(log.Fields{
			"accumulated_duration_ms": mp4.VideoTotalDuration,
			"component":               "video/mp4",
			"difference_ms":           int64(mp4.VideoTotalDuration) - int64(actualVideoDuration),
			"event":                   "duration_mismatch",
			"segment_duration_ms":     actualVideoDuration,
		}).Warn("MP4 video duration does not match segment durations")

	}

	// Set the creation time and modification time for the moov box.
	// QuickTime requires timestamps in Mac HFS format (seconds since 1904-01-01),
	// so we convert from Unix epoch by adding MacEpochOffset.
	videoTimescale := uint32(1000)
	audioTimescale := uint32(1000)
	macTime := mp4.StartTime + MacEpochOffset
	nextTrackID := uint32(len(mp4.TrackIDs) + 1)

	// mvhd.Duration must be the duration of the longest track.
	// Start with video; if audio is longer, we update below.
	movDuration := actualVideoDuration
	if mp4.AudioTotalDuration > movDuration {
		movDuration = mp4.AudioTotalDuration
	}

	mvhd := &mp4ff.MvhdBox{
		Version:          0,
		Flags:            0,
		CreationTime:     macTime,
		ModificationTime: macTime,
		Timescale:        videoTimescale,
		Duration:         movDuration,
		Rate:             0x00010000, // 1.0 playback speed (16.16 fixed point)
		Volume:           0x0100,     // 1.0 full volume (8.8 fixed point)
		NextTrackID:      nextTrackID,
	}
	init.Moov.AddChild(mvhd)

	// Set the total duration in the moov box
	mvex := mp4ff.NewMvexBox()
	mvex.AddChild(&mp4ff.MehdBox{FragmentDuration: int64(movDuration)})
	init.Moov.AddChild(mvex)

	// Add a track for the video
	switch mp4.VideoTrackName {
	case "H264", "AVC1":
		init.AddEmptyTrack(videoTimescale, "video", "und")
		includePS := true
		spsNALUs, ppsNALUs := normalizeH264ParameterSets(mp4.SPSNALUs, mp4.PPSNALUs)
		log.WithFields(log.Fields{
			"component": "video/mp4",
			"event":     "avc_parameter_sets",
			"pps":       formatNaluDebug(ppsNALUs),
			"sps":       formatNaluDebug(spsNALUs),
		}).Debug("AVC parameter sets normalized")
		if len(spsNALUs) == 0 || len(ppsNALUs) == 0 {
			// An avcC without both SPS and PPS is invalid: downstream FFmpeg-based
			// pipelines decoding this file will report "non-existing PPS 0 referenced"
			// and fail to extract any frame. Surface it loudly so the capture-side
			// parameter-set handling can be diagnosed.
			log.WithFields(log.Fields{
				"component": "video/mp4",
				"event":     "avc_parameter_sets_incomplete",
				"pps_count": len(ppsNALUs),
				"sps_count": len(spsNALUs),
			}).Error("Incomplete H264 parameter sets will produce an invalid AVC descriptor")
		}
		err := init.Moov.Traks[0].SetAVCDescriptor("avc1", spsNALUs, ppsNALUs, includePS)
		if err != nil {
			log.WithError(err).WithFields(log.Fields{
				"component": "video/mp4",
				"event":     "avc_descriptor_failed",
			}).Error("Failed to set AVC descriptor")
			if fallbackErr := addAVCDescriptorFallback(init.Moov.Traks[0], spsNALUs, ppsNALUs, uint16(mp4.width), uint16(mp4.height)); fallbackErr != nil {
				log.WithError(fallbackErr).WithFields(log.Fields{
					"component": "video/mp4",
					"event":     "avc_descriptor_fallback_failed",
				}).Error("Failed to set fallback AVC descriptor")
			} else {
				log.WithFields(log.Fields{
					"component": "video/mp4",
					"event":     "avc_descriptor_fallback_used",
				}).Warn("Using fallback AVC descriptor")
			}
		}
		init.Moov.Traks[0].Tkhd.Duration = actualVideoDuration
		init.Moov.Traks[0].Tkhd.Width = mp4ff.Fixed32(uint32(mp4.width) << 16)
		init.Moov.Traks[0].Tkhd.Height = mp4ff.Fixed32(uint32(mp4.height) << 16)
		init.Moov.Traks[0].Tkhd.CreationTime = macTime
		init.Moov.Traks[0].Tkhd.ModificationTime = macTime
		init.Moov.Traks[0].Mdia.Hdlr.Name = "agent " + utils.VERSION
		// mdhd.Duration MUST be 0 for fragmented MP4. QuickTime adds mdhd.Duration
		// to the fragment durations (mehd/sidx), so setting it non-zero doubles the
		// reported duration. Leave it at 0 so the player derives duration from fragments.
		init.Moov.Traks[0].Mdia.Mdhd.Duration = 0
		init.Moov.Traks[0].Mdia.Mdhd.CreationTime = macTime
		init.Moov.Traks[0].Mdia.Mdhd.ModificationTime = macTime
	case "H265", "HVC1":
		init.AddEmptyTrack(videoTimescale, "video", "und")
		includePS := true
		vpsNALUs, spsNALUs, ppsNALUs := normalizeH265ParameterSets(mp4.VPSNALUs, mp4.SPSNALUs, mp4.PPSNALUs)
		log.WithFields(log.Fields{
			"component": "video/mp4",
			"event":     "hevc_parameter_sets",
			"pps":       formatNaluDebug(ppsNALUs),
			"sps":       formatNaluDebug(spsNALUs),
			"vps":       formatNaluDebug(vpsNALUs),
		}).Debug("HEVC parameter sets normalized")
		if len(vpsNALUs) == 0 || len(spsNALUs) == 0 || len(ppsNALUs) == 0 {
			// An hvcC missing VPS/SPS/PPS is invalid and downstream FFmpeg-based
			// pipelines will fail to decode the recording. Surface it loudly.
			log.WithFields(log.Fields{
				"component": "video/mp4",
				"event":     "hevc_parameter_sets_incomplete",
				"pps_count": len(ppsNALUs),
				"sps_count": len(spsNALUs),
				"vps_count": len(vpsNALUs),
			}).Error("Incomplete H265 parameter sets will produce an invalid HEVC descriptor")
		}
		err := init.Moov.Traks[0].SetHEVCDescriptor("hvc1", vpsNALUs, spsNALUs, ppsNALUs, [][]byte{}, includePS)
		if err != nil {
			log.WithError(err).WithFields(log.Fields{
				"component": "video/mp4",
				"event":     "hevc_descriptor_failed",
			}).Error("Failed to set HEVC descriptor")
		}
		init.Moov.Traks[0].Tkhd.Duration = actualVideoDuration
		init.Moov.Traks[0].Tkhd.Width = mp4ff.Fixed32(uint32(mp4.width) << 16)
		init.Moov.Traks[0].Tkhd.Height = mp4ff.Fixed32(uint32(mp4.height) << 16)
		init.Moov.Traks[0].Tkhd.CreationTime = macTime
		init.Moov.Traks[0].Tkhd.ModificationTime = macTime
		init.Moov.Traks[0].Mdia.Hdlr.Name = "agent " + utils.VERSION
		// mdhd.Duration MUST be 0 for fragmented MP4 (see H264 case above).
		init.Moov.Traks[0].Mdia.Mdhd.Duration = 0
		init.Moov.Traks[0].Mdia.Mdhd.CreationTime = macTime
		init.Moov.Traks[0].Mdia.Mdhd.ModificationTime = macTime
	}

	// Try adding audio track if available and samples were recorded.
	if (mp4.AudioTrackName == "AAC" || mp4.AudioTrackName == "MP4A") && mp4.AudioTotalDuration > 0 {
		// Add an audio track to the moov box
		init.AddEmptyTrack(audioTimescale, "audio", "und")

		// Check if the same sample rate is set, otherwise we default to 48000
		audioSampleRate := 48000
		if config.Capture.IPCamera.SampleRate > 0 {
			audioSampleRate = config.Capture.IPCamera.SampleRate
		}
		// Set the audio descriptor
		err := init.Moov.Traks[1].SetAACDescriptor(29, audioSampleRate)
		if err != nil {
		}
		init.Moov.Traks[1].Tkhd.Duration = mp4.AudioTotalDuration
		init.Moov.Traks[1].Tkhd.CreationTime = macTime
		init.Moov.Traks[1].Tkhd.ModificationTime = macTime
		init.Moov.Traks[1].Mdia.Hdlr.Name = "agent " + utils.VERSION
		// mdhd.Duration MUST be 0 for fragmented MP4 (see video track comment).
		init.Moov.Traks[1].Mdia.Mdhd.Duration = 0
		init.Moov.Traks[1].Mdia.Mdhd.CreationTime = macTime
		init.Moov.Traks[1].Mdia.Mdhd.ModificationTime = macTime
	}

	// Try adding subtitle track if available
	if mp4.VideoTrackName == "VTT" || mp4.VideoTrackName == "WebVTT" {
		// Add a subtitle track to the moov box
		init.AddEmptyTrack(videoTimescale, "subtitle", "und")
		// Set the subtitle descriptor
		err := init.Moov.Traks[2].SetWvttDescriptor("")
		if err != nil {
			// log.Error("mp4.Close(): error setting VTT descriptor: " + err.Error())
			//return
		}
		init.Moov.Traks[2].Mdia.Hdlr.Name = "agent " + utils.VERSION
	}

	// We will create a fingerprint that's be encrypted with the public key, so we can verify the integrity of the file later.
	// The fingerprint will be a UUID box, which is a custom box that we can use to store the fingerprint.
	// Following fields are included in the fingerprint (UUID):
	// - Moov.Mvhd.CreationTime (the time the file was created)
	// - Moov.Mvhd.Duration (the total duration of the video)
	// - Moov.Trak.Hdlr.Name // (the name of the handler, which is the agent and version)
	// - len(Moof) // (the number of moof boxes in the file)
	// - size(Moof1) // (the size of the first moof box)
	// - size(Moof2) // (the size of the second moof box)
	// ..
	//
	// All attributes of the fingerprint are concatenated into a single string, which is then hashed using SHA-256
	// and encrypted with the public key.

	fingerprint := fmt.Sprintf("%d", init.Moov.Mvhd.CreationTime) + "_" +
		fmt.Sprintf("%d", init.Moov.Mvhd.Duration) + "_"
	if init.Moov.Trak != nil {
		fingerprint += init.Moov.Trak.Mdia.Hdlr.Name + "_"
	}
	fingerprint += fmt.Sprintf("%d", mp4.MoofBoxes) + "_" // Number of moof boxes

	for i, size := range mp4.MoofBoxSizes {
		fingerprint += fmt.Sprintf("%d", size)
		if i < len(mp4.MoofBoxSizes)-1 {
			fingerprint += "_"
		}
	}
	// Remove trailing underscore if present
	if len(fingerprint) > 0 && fingerprint[len(fingerprint)-1] == '_' {
		fingerprint = fingerprint[:len(fingerprint)-1]
	}

	// Load the private key from the configuration
	var privateKey string
	if config.Signing != nil {
		privateKey = config.Signing.PrivateKey
	}
	r := strings.NewReader(privateKey)
	pemBytes, _ := ioutil.ReadAll(r)
	block, _ := pem.Decode(pemBytes)

	if block == nil {
		// log.Error("mp4.Close(): error decoding PEM block containing private key")
		//return
	} else {
		// Parse private key
		b := block.Bytes
		key, err := x509.ParsePKCS8PrivateKey(b)
		if err != nil {
			// log.Error("mp4.Close(): error parsing private key: " + err.Error())
			//return
		} else {
			// Conver key to *rsa.PrivateKey
			rsaKey, _ := key.(*rsa.PrivateKey)
			fingerprintBytes := []byte(fingerprint)
			signature, err := encryption.SignWithPrivateKey(fingerprintBytes, rsaKey)
			if err == nil && len(signature) > 0 {
				uuid := &mp4ff.UUIDBox{}
				uuid.SetUUID("6b0c1f8e-3d2a-4f5b-9c7d-8f1e2b3c4d5e")
				uuid.UnknownPayload = signature
				init.Moov.AddChild(uuid)
			} else {
				// log.Error("mp4.Close(): error signing fingerprint: " + err.Error())
			}
		}
	}

	// Build a Segment Index (sidx) box so players can seek directly to any
	// fragment without scanning the entire file.
	if len(mp4.SegmentDurations) > 0 {
		sidx := &mp4ff.SidxBox{
			Version:                  1,
			Flags:                    0,
			ReferenceID:              uint32(mp4.VideoTrack),
			Timescale:                videoTimescale,
			EarliestPresentationTime: 0,
			FirstOffset:              0,
			SidxRefs:                 make([]mp4ff.SidxRef, 0, len(mp4.SegmentDurations)),
		}
		for i, dur := range mp4.SegmentDurations {
			sidx.SidxRefs = append(sidx.SidxRefs, mp4ff.SidxRef{
				ReferenceType:      0, // media reference
				ReferencedSize:     uint32(mp4.MoofBoxSizes[i]),
				SubSegmentDuration: uint32(dur),
				StartsWithSAP:      1,
				SAPType:            1,
			})
		}
		init.AddChild(sidx)
	}

	// Encode the ftyp + moov + sidx into a buffer to measure the total size.
	// Then compute the correct sidx.FirstOffset (the gap between the end of
	// the sidx box and the first moof, occupied by the trailing free box)
	// and re-encode with the corrected value.
	var initBuf bytes.Buffer
	if err := init.Encode(&initBuf); err != nil {
		log.Error("mp4.Close(): error encoding init segment: " + err.Error())
	}

	initSize := int64(initBuf.Len())

	// The sidx.FirstOffset is defined as the distance (in bytes) from the
	// anchor point (first byte after the sidx box) to the first byte of
	// the first referenced moof/mdat. Since sidx is the last box in init,
	// the anchor point is at initSize, and the first moof is at FreeBoxSize.
	if len(mp4.SegmentDurations) > 0 {
		if mp4.FreeBoxSize < initSize {
			// Avoid computing a negative offset and wrapping it to uint64.
			log.Error("mp4.Close(): FreeBoxSize is smaller than initSize; skipping sidx FirstOffset adjustment")
		} else {
			firstOffset := uint64(mp4.FreeBoxSize - initSize)
			// Find the sidx we added and update its FirstOffset
			for _, child := range init.Children {
				if sidxBox, ok := child.(*mp4ff.SidxBox); ok {
					sidxBox.FirstOffset = firstOffset
					break
				}
			}
			// Re-encode with the corrected FirstOffset (same size, no layout change)
			initBuf.Reset()
			if err := init.Encode(&initBuf); err != nil {
				log.Error("mp4.Close(): error re-encoding init segment: " + err.Error())
			}
			initSize = int64(initBuf.Len())
		}
	}

	if initSize > mp4.FreeBoxSize {
		log.WithFields(log.Fields{
			"component":      "video/mp4",
			"event":          "init_segment_oversized",
			"init_bytes":     initSize,
			"reserved_bytes": mp4.FreeBoxSize,
		}).Error("MP4 init segment exceeds reserved space")
	}

	// Write the init segment at the beginning of the file, overwriting the free box placeholder.
	if _, err := mp4.FileWriter.WriteAt(initBuf.Bytes(), 0); err != nil {
		log.Error("mp4.Close(): error writing init segment: " + err.Error())
	}

	// Fill any remaining reserved space with a new (smaller) free box so
	// the byte offsets of the moof/mdat boxes that follow are preserved.
	remainingSize := mp4.FreeBoxSize - initSize
	if remainingSize >= 8 { // minimum box size is 8 bytes (header only)
		newFree := mp4ff.NewFreeBox(make([]byte, remainingSize-8))
		var freeBuf bytes.Buffer
		if err := newFree.Encode(&freeBuf); err != nil {
			log.Error("mp4.Close(): error encoding free box: " + err.Error())
		}
		if _, err := mp4.FileWriter.WriteAt(freeBuf.Bytes(), initSize); err != nil {
			log.Error("mp4.Close(): error writing free box: " + err.Error())
		}
	}

	if err := mp4.FileWriter.Sync(); err != nil {
		log.Error("mp4.Close(): error syncing file: " + err.Error())
	}
	mp4.FileWriter.Close()
}

// annexBToLengthPrefixed converts Annex B formatted H264 data (with start codes)
// into length-prefixed NAL units (4-byte length before each NAL unit).
func annexBToLengthPrefixed(data []byte) ([]byte, error) {
	var out bytes.Buffer

	// Find start codes and split NAL units
	nalus := splitNALUs(data)
	if len(nalus) == 0 {
		return nil, fmt.Errorf("no NAL units found")
	}

	for _, nalu := range nalus {
		// Remove Annex B start codes (0x000001 or 0x00000001) from the beginning of each NALU
		nalu = removeAnnexBStartCode(nalu)
		if len(nalu) == 0 {
			continue
		}
		// Write 4-byte big-endian length
		length := uint32(len(nalu))
		lenBytes := []byte{
			byte(length >> 24),
			byte(length >> 16),
			byte(length >> 8),
			byte(length),
		}
		out.Write(lenBytes)
		out.Write(nalu)
	}

	return out.Bytes(), nil
}

// removeAnnexBStartCode removes a leading Annex B start code from a NALU if present.
func removeAnnexBStartCode(nalu []byte) []byte {
	if len(nalu) >= 4 && nalu[0] == 0x00 && nalu[1] == 0x00 {
		if nalu[2] == 0x01 {
			return nalu[3:]
		}
		if nalu[2] == 0x00 && nalu[3] == 0x01 {
			return nalu[4:]
		}
	}
	return nalu
}

// sanitizeParameterSets removes Annex B start codes and drops empty NALUs.
func sanitizeParameterSets(nalus [][]byte) [][]byte {
	if len(nalus) == 0 {
		return nalus
	}
	clean := make([][]byte, 0, len(nalus))
	for _, nalu := range nalus {
		trimmed := removeAnnexBStartCode(nalu)
		if len(trimmed) == 0 {
			continue
		}
		clean = append(clean, trimmed)
	}
	return clean
}

// normalizeH264ParameterSets splits Annex B blobs and extracts SPS/PPS NALUs.
func normalizeH264ParameterSets(spsIn [][]byte, ppsIn [][]byte) ([][]byte, [][]byte) {
	all := make([][]byte, 0, len(spsIn)+len(ppsIn))
	all = append(all, spsIn...)
	all = append(all, ppsIn...)
	var spsOut [][]byte
	var ppsOut [][]byte
	for _, blob := range all {
		for _, nalu := range splitParamSetNALUs(blob) {
			nalu = removeAnnexBStartCode(nalu)
			if len(nalu) == 0 {
				continue
			}
			typ := nalu[0] & 0x1F
			switch typ {
			case 7:
				spsOut = append(spsOut, nalu)
			case 8:
				ppsOut = append(ppsOut, nalu)
			}
		}
	}
	if len(spsOut) == 0 {
		spsOut = sanitizeParameterSets(spsIn)
	}
	if len(ppsOut) == 0 {
		ppsOut = sanitizeParameterSets(ppsIn)
	}
	return spsOut, ppsOut
}

// normalizeH265ParameterSets splits Annex B blobs and extracts VPS/SPS/PPS NALUs.
func normalizeH265ParameterSets(vpsIn [][]byte, spsIn [][]byte, ppsIn [][]byte) ([][]byte, [][]byte, [][]byte) {
	all := make([][]byte, 0, len(vpsIn)+len(spsIn)+len(ppsIn))
	all = append(all, vpsIn...)
	all = append(all, spsIn...)
	all = append(all, ppsIn...)
	var vpsOut [][]byte
	var spsOut [][]byte
	var ppsOut [][]byte
	for _, blob := range all {
		for _, nalu := range splitParamSetNALUs(blob) {
			nalu = removeAnnexBStartCode(nalu)
			if len(nalu) == 0 {
				continue
			}
			typ := (nalu[0] >> 1) & 0x3F
			switch typ {
			case 32:
				vpsOut = append(vpsOut, nalu)
			case 33:
				spsOut = append(spsOut, nalu)
			case 34:
				ppsOut = append(ppsOut, nalu)
			}
		}
	}
	if len(vpsOut) == 0 {
		vpsOut = sanitizeParameterSets(vpsIn)
	}
	if len(spsOut) == 0 {
		spsOut = sanitizeParameterSets(spsIn)
	}
	if len(ppsOut) == 0 {
		ppsOut = sanitizeParameterSets(ppsIn)
	}
	return vpsOut, spsOut, ppsOut
}

// splitParamSetNALUs splits Annex B parameter set blobs; raw NALUs are returned as-is.
func splitParamSetNALUs(blob []byte) [][]byte {
	if len(blob) == 0 {
		return nil
	}
	if findStartCode(blob, 0) >= 0 {
		return splitNALUs(blob)
	}
	return [][]byte{blob}
}

func formatNaluDebug(nalus [][]byte) string {
	if len(nalus) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(nalus))
	for _, nalu := range nalus {
		if len(nalu) == 0 {
			parts = append(parts, "len=0")
			continue
		}
		max := 8
		if len(nalu) < max {
			max = len(nalu)
		}
		parts = append(parts, fmt.Sprintf("len=%d head=%x", len(nalu), nalu[:max]))
	}
	return strings.Join(parts, "; ")
}

func addAVCDescriptorFallback(trak *mp4ff.TrakBox, spsNALUs, ppsNALUs [][]byte, width, height uint16) error {
	if trak == nil || trak.Mdia == nil || trak.Mdia.Minf == nil || trak.Mdia.Minf.Stbl == nil || trak.Mdia.Minf.Stbl.Stsd == nil {
		return fmt.Errorf("missing trak stsd")
	}
	if len(spsNALUs) == 0 {
		return fmt.Errorf("no SPS NALU available")
	}
	decConfRec, err := buildAVCDecConfRecFromSPS(spsNALUs, ppsNALUs)
	if err != nil {
		return err
	}
	if width == 0 && trak.Tkhd != nil {
		width = uint16(uint32(trak.Tkhd.Width) >> 16)
	}
	if height == 0 && trak.Tkhd != nil {
		height = uint16(uint32(trak.Tkhd.Height) >> 16)
	}
	if width > 0 && height > 0 && trak.Tkhd != nil {
		trak.Tkhd.Width = mp4ff.Fixed32(uint32(width) << 16)
		trak.Tkhd.Height = mp4ff.Fixed32(uint32(height) << 16)
	}
	avcC := &mp4ff.AvcCBox{DecConfRec: *decConfRec}
	avcx := mp4ff.CreateVisualSampleEntryBox("avc1", width, height, avcC)
	trak.Mdia.Minf.Stbl.Stsd.AddChild(avcx)
	return nil
}

func buildAVCDecConfRecFromSPS(spsNALUs, ppsNALUs [][]byte) (*avc.DecConfRec, error) {
	if len(spsNALUs) == 0 {
		return nil, fmt.Errorf("no SPS NALU available")
	}
	sps := spsNALUs[0]
	if len(sps) < 4 {
		return nil, fmt.Errorf("SPS too short: len=%d", len(sps))
	}
	// SPS NALU: byte 0 is NAL header, next 3 bytes are profile/compat/level.
	dec := &avc.DecConfRec{
		AVCProfileIndication: sps[1],
		ProfileCompatibility: sps[2],
		AVCLevelIndication:   sps[3],
		SPSnalus:             spsNALUs,
		PPSnalus:             ppsNALUs,
		ChromaFormat:         1,
		BitDepthLumaMinus1:   0,
		BitDepthChromaMinus1: 0,
		NumSPSExt:            0,
		NoTrailingInfo:       true,
	}
	return dec, nil
}

// splitNALUs splits Annex B data into raw NAL units without start codes.
func splitNALUs(data []byte) [][]byte {
	var nalus [][]byte
	start := 0

	for start < len(data) {
		// Find next start code (0x000001 or 0x00000001)
		i := findStartCode(data, start+3)
		if i < 0 {
			// Last NALU till end of data
			nalus = append(nalus, data[start:])
			break
		}
		// NAL unit is between start and i
		nalus = append(nalus, data[start:i])
		start = i
	}

	return nalus
}

// findStartCode returns the index of the next Annex B start code (0x000001 or 0x00000001) after pos, or -1 if none.
func findStartCode(data []byte, pos int) int {
	for i := pos; i+3 < len(data); i++ {
		if data[i] == 0x00 && data[i+1] == 0x00 {
			if data[i+2] == 0x01 {
				return i
			}
			if i+3 < len(data) && data[i+2] == 0x00 && data[i+3] == 0x01 {
				return i
			}
		}
	}
	return -1
}

// FindSyncword searches for the AAC syncword (0xFFF0) in the given byte slice starting from the specified offset.
func FindSyncword(aac []byte, offset int) int {
	for i := offset; i < len(aac)-1; i++ {
		if aac[i] == 0xFF && aac[i+1]&0xF0 == 0xF0 {
			return i
		}
	}
	return -1
}

// Table 31 – Profiles
// index      profile
//   0        Main profile
//   1        Low Complexity profile (LC)
//   2        Scalable Sampling Rate profile (SSR)
//   3        (reserved)

type START_CODE_TYPE int

const (
	START_CODE_3 START_CODE_TYPE = 3
	START_CODE_4 START_CODE_TYPE = 4
)

func FindStartCode(nalu []byte, offset int) (int, START_CODE_TYPE) {
	idx := bytes.Index(nalu[offset:], []byte{0x00, 0x00, 0x01})
	switch {
	case idx > 0:
		if nalu[offset+idx-1] == 0x00 {
			return offset + idx - 1, START_CODE_4
		}
		fallthrough
	case idx == 0:
		return offset + idx, START_CODE_3
	}
	return -1, START_CODE_3
}

func SplitFrame(frames []byte, onFrame func(nalu []byte) bool) {
	beg, sc := FindStartCode(frames, 0)
	for beg >= 0 {
		end, sc2 := FindStartCode(frames, beg+int(sc))
		if end == -1 {
			if onFrame != nil {
				onFrame(frames[beg+int(sc):])
			}
			break
		}
		if onFrame != nil && onFrame(frames[beg+int(sc):end]) == false {
			break
		}
		beg = end
		sc = sc2
	}
}

func SplitFrameWithStartCode(frames []byte, onFrame func(nalu []byte) bool) {
	beg, sc := FindStartCode(frames, 0)
	for beg >= 0 {
		end, sc2 := FindStartCode(frames, beg+int(sc))
		if end == -1 {
			if onFrame != nil && (beg+int(sc)) < len(frames) {
				onFrame(frames[beg:])
			}
			break
		}
		if onFrame != nil && (beg+int(sc)) < end && onFrame(frames[beg:end]) == false {
			break
		}
		beg = end
		sc = sc2
	}
}

func SplitAACFrame(frames []byte, onFrame func(started bool, aac []byte)) {
	var adts ADTS_Frame_Header
	start := FindSyncword(frames, 0)
	started := false
	for start >= 0 {
		adts.Decode(frames[start:])
		onFrame(started, frames[start:start+int(adts.Variable_Header.Frame_length)])
		start = FindSyncword(frames, start+int(adts.Variable_Header.Frame_length))
		started = true
	}
}

type AAC_PROFILE int

const (
	MAIN AAC_PROFILE = iota
	LC
	SSR
)

type AAC_SAMPLING_FREQUENCY int

const (
	AAC_SAMPLE_96000 AAC_SAMPLING_FREQUENCY = iota
	AAC_SAMPLE_88200
	AAC_SAMPLE_64000
	AAC_SAMPLE_48000
	AAC_SAMPLE_44100
	AAC_SAMPLE_32000
	AAC_SAMPLE_24000
	AAC_SAMPLE_22050
	AAC_SAMPLE_16000
	AAC_SAMPLE_12000
	AAC_SAMPLE_11025
	AAC_SAMPLE_8000
	AAC_SAMPLE_7350
)

var AAC_Sampling_Idx [13]int = [13]int{96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350}

// Table 4 – Syntax of adts_sequence()
// adts_sequence() {
//         while (nextbits() == syncword) {
//             adts_frame();
//         }
// }
// Table 5 – Syntax of adts_frame()
// adts_frame() {
//     adts_fixed_header();
//     adts_variable_header();
//     if (number_of_raw_data_blocks_in_frame == 0) {
//         adts_error_check();
//         raw_data_block();
//     }
//     else {
//         adts_header_error_check();
//         for (i = 0; i <= number_of_raw_data_blocks_in_frame;i++ {
//             raw_data_block();
//             adts_raw_data_block_error_check();
//         }
//     }
// }

// adts_fixed_header()
// {
//         syncword;                         12           bslbf
//         ID;                                1            bslbf
//         layer;                          2            uimsbf
//         protection_absent;              1            bslbf
//         profile;                        2            uimsbf
//         sampling_frequency_index;       4            uimsbf
//         private_bit;                    1            bslbf
//         channel_configuration;          3            uimsbf
//         original/copy;                  1            bslbf
//         home;                           1            bslbf
// }

type ADTS_Fix_Header struct {
	ID                       uint8
	Layer                    uint8
	Protection_absent        uint8
	Profile                  uint8
	Sampling_frequency_index uint8
	Private_bit              uint8
	Channel_configuration    uint8
	Originalorcopy           uint8
	Home                     uint8
}

// adts_variable_header() {
//      copyright_identification_bit;               1      bslbf
//      copyright_identification_start;             1      bslbf
//      frame_length;                               13     bslbf
//      adts_buffer_fullness;                       11     bslbf
//      number_of_raw_data_blocks_in_frame;         2      uimsfb
// }

type ADTS_Variable_Header struct {
	Copyright_identification_bit       uint8
	copyright_identification_start     uint8
	Frame_length                       uint16
	Adts_buffer_fullness               uint16
	Number_of_raw_data_blocks_in_frame uint8
}

type ADTS_Frame_Header struct {
	Fix_Header      ADTS_Fix_Header
	Variable_Header ADTS_Variable_Header
}

func NewAdtsFrameHeader() *ADTS_Frame_Header {
	return &ADTS_Frame_Header{
		Fix_Header: ADTS_Fix_Header{
			ID:                       0,
			Layer:                    0,
			Protection_absent:        1,
			Profile:                  uint8(MAIN),
			Sampling_frequency_index: uint8(AAC_SAMPLE_44100),
			Private_bit:              0,
			Channel_configuration:    0,
			Originalorcopy:           0,
			Home:                     0,
		},

		Variable_Header: ADTS_Variable_Header{
			copyright_identification_start:     0,
			Copyright_identification_bit:       0,
			Frame_length:                       0,
			Adts_buffer_fullness:               0,
			Number_of_raw_data_blocks_in_frame: 0,
		},
	}
}

func (frame *ADTS_Frame_Header) Decode(aac []byte) {
	_ = aac[6]
	frame.Fix_Header.ID = aac[1] >> 3
	frame.Fix_Header.Layer = aac[1] >> 1 & 0x03
	frame.Fix_Header.Protection_absent = aac[1] & 0x01
	frame.Fix_Header.Profile = aac[2] >> 6 & 0x03
	frame.Fix_Header.Sampling_frequency_index = aac[2] >> 2 & 0x0F
	frame.Fix_Header.Private_bit = aac[2] >> 1 & 0x01
	frame.Fix_Header.Channel_configuration = (aac[2] & 0x01 << 2) | (aac[3] >> 6)
	frame.Fix_Header.Originalorcopy = aac[3] >> 5 & 0x01
	frame.Fix_Header.Home = aac[3] >> 4 & 0x01
	frame.Variable_Header.Copyright_identification_bit = aac[3] >> 3 & 0x01
	frame.Variable_Header.copyright_identification_start = aac[3] >> 2 & 0x01
	frame.Variable_Header.Frame_length = (uint16(aac[3]&0x03) << 11) | (uint16(aac[4]) << 3) | (uint16(aac[5]>>5) & 0x07)
	frame.Variable_Header.Adts_buffer_fullness = (uint16(aac[5]&0x1F) << 6) | uint16(aac[6]>>2)
	frame.Variable_Header.Number_of_raw_data_blocks_in_frame = aac[6] & 0x03
}

func (frame *ADTS_Frame_Header) Encode() []byte {
	var hdr []byte
	if frame.Fix_Header.Protection_absent == 1 {
		hdr = make([]byte, 7)
	} else {
		hdr = make([]byte, 9)
	}
	hdr[0] = 0xFF
	hdr[1] = 0xF0
	hdr[1] = hdr[1] | (frame.Fix_Header.ID << 3) | (frame.Fix_Header.Layer << 1) | frame.Fix_Header.Protection_absent
	hdr[2] = frame.Fix_Header.Profile<<6 | frame.Fix_Header.Sampling_frequency_index<<2 | frame.Fix_Header.Private_bit<<1 | frame.Fix_Header.Channel_configuration>>2
	hdr[3] = frame.Fix_Header.Channel_configuration<<6 | frame.Fix_Header.Originalorcopy<<5 | frame.Fix_Header.Home<<4
	hdr[3] = hdr[3] | frame.Variable_Header.copyright_identification_start<<3 | frame.Variable_Header.Copyright_identification_bit<<2 | byte(frame.Variable_Header.Frame_length<<11)
	hdr[4] = byte(frame.Variable_Header.Frame_length >> 3)
	hdr[5] = byte((frame.Variable_Header.Frame_length&0x07)<<5) | byte(frame.Variable_Header.Adts_buffer_fullness>>3)
	hdr[6] = byte(frame.Variable_Header.Adts_buffer_fullness&0x3F<<2) | frame.Variable_Header.Number_of_raw_data_blocks_in_frame
	return hdr
}

func SampleToAACSampleIndex(sampling int) int {
	for i, v := range AAC_Sampling_Idx {
		if v == sampling {
			return i
		}
	}
	return -1
}

func AACSampleIdxToSample(idx int) int {
	return AAC_Sampling_Idx[idx]
}

// +--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------+
// |  audio object type(5 bits)  |  sampling frequency index(4 bits) |   channel configuration(4 bits)  | GA framelength flag(1 bits) |  GA Depends on core coder(1 bits) | GA Extension Flag(1 bits) |
// +--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------+

type AudioSpecificConfiguration struct {
	Audio_object_type        uint8
	Sample_freq_index        uint8
	Channel_configuration    uint8
	GA_framelength_flag      uint8
	GA_depends_on_core_coder uint8
	GA_extension_flag        uint8
}

func NewAudioSpecificConfiguration() *AudioSpecificConfiguration {
	return &AudioSpecificConfiguration{
		Audio_object_type:        0,
		Sample_freq_index:        0,
		Channel_configuration:    0,
		GA_framelength_flag:      0,
		GA_depends_on_core_coder: 0,
		GA_extension_flag:        0,
	}
}

func (asc *AudioSpecificConfiguration) Encode() []byte {
	buf := make([]byte, 2)
	buf[0] = (asc.Audio_object_type & 0x1f << 3) | (asc.Sample_freq_index & 0x0F >> 1)
	buf[1] = (asc.Sample_freq_index & 0x0F << 7) | (asc.Channel_configuration & 0x0F << 3) | (asc.GA_framelength_flag & 0x01 << 2) | (asc.GA_depends_on_core_coder & 0x01 << 1) | (asc.GA_extension_flag & 0x01)
	return buf
}

func (asc *AudioSpecificConfiguration) Decode(buf []byte) error {

	if len(buf) < 2 {
		return errors.New("len of buf < 2 ")
	}

	asc.Audio_object_type = buf[0] >> 3
	asc.Sample_freq_index = (buf[0] & 0x07 << 1) | (buf[1] >> 7)
	asc.Channel_configuration = buf[1] >> 3 & 0x0F
	asc.GA_framelength_flag = buf[1] >> 2 & 0x01
	asc.GA_depends_on_core_coder = buf[1] >> 1 & 0x01
	asc.GA_extension_flag = buf[1] & 0x01
	return nil
}

func ConvertADTSToASC(frame []byte) (*AudioSpecificConfiguration, error) {
	if len(frame) < 7 {
		return nil, errors.New("len of frame < 7")
	}
	adts := NewAdtsFrameHeader()
	adts.Decode(frame)
	asc := NewAudioSpecificConfiguration()
	asc.Audio_object_type = adts.Fix_Header.Profile + 1
	asc.Channel_configuration = adts.Fix_Header.Channel_configuration
	asc.Sample_freq_index = adts.Fix_Header.Sampling_frequency_index
	return asc, nil
}

func ConvertASCToADTS(asc []byte, aacbytes int) (*ADTS_Frame_Header, error) {
	aac_asc := NewAudioSpecificConfiguration()
	err := aac_asc.Decode(asc)
	if err != nil {
		return nil, err
	}
	aac_adts := NewAdtsFrameHeader()
	aac_adts.Fix_Header.Profile = aac_asc.Audio_object_type - 1
	aac_adts.Fix_Header.Channel_configuration = aac_asc.Channel_configuration
	aac_adts.Fix_Header.Sampling_frequency_index = aac_asc.Sample_freq_index
	aac_adts.Fix_Header.Protection_absent = 1
	aac_adts.Variable_Header.Adts_buffer_fullness = 0x3F
	aac_adts.Variable_Header.Frame_length = uint16(aacbytes)
	return aac_adts, nil
}
