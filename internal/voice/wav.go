package voice

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
)

func validateRecordedWAV(path string) error {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer root.Close()
	f, err := root.Open(filepath.Base(path))
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	var header [12]byte
	if _, err := io.ReadFull(f, header[:]); err != nil ||
		string(header[:4]) != "RIFF" || string(header[8:]) != "WAVE" {
		return fmt.Errorf("the recorder did not write a WAV file")
	}
	end := int64(binary.LittleEndian.Uint32(header[4:8])) + 8
	if end > info.Size() {
		return fmt.Errorf("the recorder did not finish writing the WAV file")
	}
	var chunk [8]byte
	for offset := int64(len(header)); offset+int64(len(chunk)) <= end; {
		if _, err := f.ReadAt(chunk[:], offset); err != nil {
			return err
		}
		size := int64(binary.LittleEndian.Uint32(chunk[4:]))
		offset += int64(len(chunk))
		if size > end-offset {
			return fmt.Errorf("the recorder wrote a truncated WAV chunk")
		}
		if string(chunk[:4]) == "data" && size >= 2 && size%2 == 0 {
			return nil
		}
		offset += size + size%2
	}
	return fmt.Errorf("the recording contains no complete audio samples")
}

// PrepareWAV normalizes a recording for Chromium's virtual microphone.
func PrepareWAV(ctx context.Context, path string) (string, func(), error) {
	return prepareWAV(ctx, path, "")
}

func prepareDictationWAV(ctx context.Context, path string) (string, func(), error) {
	// Trim only the outer silence so a pause within speech remains intact.
	// Add a short lead-in because Chrome can consume samples before the site's
	// recorder is ready.
	const trimEdge = "silenceremove=start_periods=1:start_duration=0.1:start_threshold=-50dB"
	filter := "atrim=duration=298," + trimEdge + ",areverse," + trimEdge + ",areverse,dynaudnorm=f=250:g=15:m=20,adelay=1200:all=1,apad=pad_dur=0.35"
	return prepareWAV(ctx, path, filter)
}

func prepareWAV(ctx context.Context, path, audioFilter string) (string, func(), error) {
	file, err := os.Stat(path)
	if err != nil {
		return "", nil, err
	}
	if !file.Mode().IsRegular() {
		return "", nil, fmt.Errorf("choose a regular audio file")
	}
	dir, err := os.MkdirTemp("", "duckchat-audio-")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	result := filepath.Join(dir, "input.wav")
	args := []string{"-nostdin", "-loglevel", "error", "-protocol_whitelist", "file,pipe",
		"-i", "file:" + path, "-t", "300", "-map", "0:a:0", "-ac", "1", "-ar", "48000", "-c:a", "pcm_s16le"}
	if audioFilter != "" {
		args = append(args, "-af", audioFilter)
	}
	// #nosec G204 -- invokes fixed ffmpeg binary with argv (no shell) and file:-scoped local input.
	cmd := exec.CommandContext(ctx, "ffmpeg", append(args, result)...)
	if output, err := cmd.CombinedOutput(); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("prepare audio with FFmpeg: %w %s", err, output)
	}
	return result, cleanup, nil
}
