package video

import (
	"bufio"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
	"github.com/kerberos-io/agent/machinery/src/models"
)

// fullDisk writes to the file until the space is used, as a full disk does: a
// write that does not fit is written in part.
type fullDisk struct {
	file  *os.File
	space int
}

func (d *fullDisk) Write(p []byte) (int, error) {
	n := min(len(p), d.space)
	d.space -= n
	written, err := d.file.Write(p[:n])
	if err == nil && n < len(p) {
		err = syscall.ENOSPC
	}
	return written, err
}

// recordOnDisk records 30 seconds at 25 fps, about 3 MB, with the given space.
func recordOnDisk(t *testing.T, space int) *MP4 {
	t.Helper()
	recording := NewMP4(filepath.Join(t.TempDir(), "recording.mp4"),
		[][]byte{{0x67, 0x42, 0xc0, 0x1e, 0xd9, 0x00, 0xa0, 0x47, 0xfe, 0xc8}}, [][]byte{{0x68, 0xce, 0x38, 0x80}}, nil, 30)
	recording.Writer = bufio.NewWriterSize(&fullDisk{file: recording.FileWriter, space: space}, 64*1024)
	if err := mp4ff.NewFreeBox(make([]byte, recording.FreeBoxSize-8)).Encode(recording.Writer); err != nil {
		t.Fatal(err)
	}
	recording.SetWidth(640)
	recording.SetHeight(480)
	track := recording.AddVideoTrack("H264")
	for i := 0; i < 750; i++ {
		frame := make([]byte, 4000)
		for j := range frame {
			frame[j] = 0xff
		}
		copy(frame, []byte{0, 0, 0, 1, 0x41})
		if i%50 == 0 {
			frame[4] = 0x65
		}
		if err := recording.AddSampleToTrack(track, i%50 == 0, frame, uint64(i*40), 0); err != nil {
			t.Fatal(err)
		}
	}
	recording.Close(&models.Config{Signing: &models.Signing{}})
	return recording
}

func TestMP4OnFullDisk(t *testing.T) {
	for name, test := range map[string]struct {
		space    int
		complete bool
	}{
		"enough space":           {space: 10_000_000, complete: true},
		"full in the middle":     {space: 1_500_000},
		"full just after a part": {space: 2_000_100},
	} {
		t.Run(name, func(t *testing.T) {
			recording := recordOnDisk(t, test.space)
			parsed, err := mp4ff.ReadMP4File(recording.FileName)
			if err != nil {
				t.Fatalf("the file is damaged: %v", err)
			}
			var frames, duration uint64
			for _, segment := range parsed.Segments {
				for _, fragment := range segment.Fragments {
					for _, trun := range fragment.Moof.Traf.Truns {
						frames += uint64(trun.SampleCount())
						duration += trun.Duration(fragment.Moof.Traf.Tfhd.DefaultSampleDuration)
					}
				}
			}
			if frames == 0 || (frames == 750) != test.complete {
				t.Errorf("%d frames in the file", frames)
			}
			if duration != recording.VideoTotalDuration || parsed.Moov.Mvhd.Duration != duration || uint64(recording.SampleCount) != frames {
				t.Errorf("file has %d ms and %d frames, header says %d ms, upload gets %d ms and %d frames",
					duration, frames, parsed.Moov.Mvhd.Duration, recording.VideoTotalDuration, recording.SampleCount)
			}
		})
	}
}

func TestMP4WithoutAnySpaceLeavesNoFile(t *testing.T) {
	recording := recordOnDisk(t, 10_000)
	if _, err := os.Stat(recording.FileName); !os.IsNotExist(err) {
		t.Errorf("a file without video stays behind: %v", err)
	}
	if recording.VideoTotalDuration != 0 {
		t.Errorf("duration %d for a recording that was not written", recording.VideoTotalDuration)
	}
}
