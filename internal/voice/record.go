package voice

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
)

type stopMethod int

const (
	stopSIGINT stopMethod = iota
	stopStdinQ
)

type recorderPlan struct {
	name     string
	args     []string
	stopMode stopMethod
	label    string
	device   string
	hint     string
}

const (
	maxRecorderStderrBytes = 4096
	recorderStartupProbe   = 250 * time.Millisecond
	recorderStopTimeout    = 5 * time.Second
	deviceListTimeout      = 10 * time.Second
)

const (
	windowsMicHint = "check Windows Settings > Privacy & security > Microphone and ensure your microphone is connected (or set DUCKCHAT_AUDIO_DEVICE to choose a specific DirectShow device name)"
	macOSMicHint   = "check System Settings > Privacy & Security > Microphone, allow your terminal app, then fully quit and reopen it (or set DUCKCHAT_AUDIO_DEVICE to choose a specific AVFoundation device index)"
)

var (
	dshowQuotedRe       = regexp.MustCompile(`"([^"]+)"`)
	avfoundationEntryRe = regexp.MustCompile(`\[(\d+)\]\s+(.+)$`)
)

type cappedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.max <= 0 {
		return len(p), nil
	}
	if len(p) >= b.max {
		b.buf.Reset()
		b.buf.Write(p[len(p)-b.max:])
		return len(p), nil
	}
	if overflow := b.buf.Len() + len(p) - b.max; overflow > 0 {
		data := append([]byte(nil), b.buf.Bytes()[overflow:]...)
		b.buf.Reset()
		b.buf.Write(data)
	}
	b.buf.Write(p)
	return len(p), nil
}

func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func recordDictation(ctx context.Context) (string, func(), error) {
	plan, err := selectRecorderPlan(
		runtime.GOOS,
		"",
		strings.TrimSpace(os.Getenv("DUCKCHAT_AUDIO_DEVICE")),
		exec.LookPath,
		func(format string) (string, error) {
			return listFFmpegDevices(ctx, format)
		},
		hasPulseAudio,
	)
	if err != nil {
		return "", nil, err
	}
	dir, err := os.MkdirTemp("", "duckchat-record-")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	wav := filepath.Join(dir, "recording.wav")
	plan.args = append(plan.args, wav)

	cmd, err := newRecorderCommand(ctx, plan)
	if err != nil {
		cleanup()
		return "", nil, err
	}
	var stdin io.WriteCloser
	if plan.stopMode == stopStdinQ {
		stdin, err = cmd.StdinPipe()
		if err != nil {
			cleanup()
			return "", nil, fmt.Errorf("open %s input pipe: %w", plan.label, err)
		}
	}
	stderr := &cappedBuffer{max: maxRecorderStderrBytes}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		if stdin != nil {
			_ = stdin.Close()
		}
		cleanup()
		return "", nil, formatRecorderError(plan, "start microphone recording", err, stderr.String())
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	// Catch immediate startup errors (missing permission, busy/invalid device)
	// before blocking on stdin for Enter.
	probe := time.NewTimer(recorderStartupProbe)
	select {
	case waitErr := <-waitCh:
		probe.Stop()
		if stdin != nil {
			_ = stdin.Close()
		}
		cleanup()
		if ctx.Err() != nil {
			return "", nil, ctx.Err()
		}
		if waitErr == nil {
			waitErr = errors.New("recorder exited before recording started")
		}
		return "", nil, formatRecorderError(plan, "start microphone recording", waitErr, stderr.String())
	case <-probe.C:
	case <-ctx.Done():
		probe.Stop()
		_, _ = stopRecorderProcess(plan, cmd, stdin, waitCh)
		cleanup()
		return "", nil, ctx.Err()
	}

	if plan.device != "" {
		fmt.Fprintf(os.Stderr, "Recording from %q (%s). Press Enter to stop and transcribe.\n", plan.device, plan.label)
	} else {
		fmt.Println("Recording. Press Enter to stop and transcribe.")
	}
	_, readErr := bufio.NewReader(os.Stdin).ReadString('\n')
	stopErr, waitErr := stopRecorderProcess(plan, cmd, stdin, waitCh)

	if readErr != nil {
		cleanup()
		return "", nil, readErr
	}
	if ctx.Err() != nil {
		cleanup()
		return "", nil, ctx.Err()
	}
	if !isExpectedStop(plan, stopErr, waitErr) {
		cleanup()
		return "", nil, formatRecorderError(plan, "record microphone audio", waitErr, stderr.String())
	}
	if err := validateRecordedWAV(wav); err != nil {
		cleanup()
		return "", nil, formatRecorderError(plan, "record microphone audio", err, stderr.String())
	}
	return wav, cleanup, nil
}

func newRecorderCommand(ctx context.Context, plan recorderPlan) (*exec.Cmd, error) {
	switch plan.name {
	case "pw-record":
		// #nosec G204 -- invokes fixed pw-record binary with argv (no shell).
		return exec.CommandContext(ctx, "pw-record", plan.args...), nil
	case "arecord":
		// #nosec G204 -- invokes fixed arecord binary with argv (no shell).
		return exec.CommandContext(ctx, "arecord", plan.args...), nil
	case "ffmpeg":
		// #nosec G204 -- invokes fixed ffmpeg binary with argv (no shell).
		return exec.CommandContext(ctx, "ffmpeg", plan.args...), nil
	default:
		return nil, fmt.Errorf("unsupported microphone recorder %q", plan.name)
	}
}

func stopRecorderProcess(plan recorderPlan, cmd *exec.Cmd, stdin io.WriteCloser, waitCh <-chan error) (error, error) {
	var stopErr error
	switch plan.stopMode {
	case stopStdinQ:
		if stdin != nil {
			_, stopErr = io.WriteString(stdin, "q\n")
			_ = stdin.Close()
		}
	default:
		if cmd.Process != nil {
			stopErr = cmd.Process.Signal(os.Interrupt)
		}
	}

	timer := time.NewTimer(recorderStopTimeout)
	defer timer.Stop()
	select {
	case waitErr := <-waitCh:
		return stopErr, waitErr
	case <-timer.C:
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		return stopErr, <-waitCh
	}
}

func isExpectedStop(plan recorderPlan, stopErr, waitErr error) bool {
	if waitErr == nil {
		return true
	}
	if plan.stopMode == stopSIGINT {
		// PipeWire (pw-record) and ALSA (arecord) can exit with code 1 on SIGINT
		// even after finalizing the WAV header.
		var exitErr *exec.ExitError
		return stopErr == nil && errors.As(waitErr, &exitErr) && exitErr.ExitCode() == 1
	}
	return false
}

func formatRecorderError(plan recorderPlan, action string, err error, stderr string) error {
	detail := terminalDraft(stderr)
	msg := fmt.Sprintf("%s with %s: %v", action, plan.label, err)
	if detail != "" {
		msg += " (" + detail + ")"
	}
	if plan.hint != "" {
		msg += ". Hint: " + plan.hint
	}
	return errors.New(msg)
}

func selectRecorderPlan(
	goos string,
	wav string,
	deviceOverride string,
	lookPath func(string) (string, error),
	listDevices func(format string) (string, error),
	hasPulse func() bool,
) (recorderPlan, error) {
	appendWAV := func(args []string) []string {
		if wav == "" {
			return args
		}
		return append(args, wav)
	}
	switch goos {
	case "linux":
		if _, err := lookPath("pw-record"); err == nil {
			return recorderPlan{
				name:     "pw-record",
				args:     appendWAV([]string{"--rate", "48000", "--channels", "1", "--format", "s16"}),
				stopMode: stopSIGINT,
				label:    "PipeWire",
			}, nil
		}
		if _, err := lookPath("arecord"); err == nil {
			return recorderPlan{
				name:     "arecord",
				args:     appendWAV([]string{"-q", "-f", "S16_LE", "-r", "48000", "-c", "1", "-t", "wav"}),
				stopMode: stopSIGINT,
				label:    "ALSA",
			}, nil
		}
		if _, err := lookPath("ffmpeg"); err == nil {
			input := "default"
			if deviceOverride != "" {
				input = deviceOverride
			}
			if hasPulse != nil && hasPulse() {
				return recorderPlan{
					name:     "ffmpeg",
					args:     appendWAV([]string{"-hide_banner", "-loglevel", "error", "-f", "pulse", "-i", input, "-ac", "1", "-ar", "48000", "-c:a", "pcm_s16le", "-y"}),
					stopMode: stopStdinQ,
					label:    "FFmpeg (PulseAudio)",
					device:   deviceOverride,
				}, nil
			}
			return recorderPlan{
				name:     "ffmpeg",
				args:     appendWAV([]string{"-hide_banner", "-loglevel", "error", "-f", "alsa", "-i", input, "-ac", "1", "-ar", "48000", "-c:a", "pcm_s16le", "-y"}),
				stopMode: stopStdinQ,
				label:    "FFmpeg (ALSA)",
				device:   deviceOverride,
			}, nil
		}
		return recorderPlan{}, errors.New("no supported microphone recorder found on Linux (install PipeWire pw-record, ALSA arecord, or FFmpeg)")

	case "windows":
		if _, err := lookPath("ffmpeg"); err != nil {
			return recorderPlan{}, errors.New("FFmpeg is required for microphone recording on Windows; install FFmpeg and ensure it is on PATH")
		}
		device := strings.TrimPrefix(strings.TrimSpace(deviceOverride), "audio=")
		if device == "" {
			output, err := listDevices("dshow")
			if err != nil && strings.TrimSpace(output) == "" {
				return recorderPlan{}, fmt.Errorf("list Windows audio input devices with FFmpeg: %w. Hint: %s", err, windowsMicHint)
			}
			devices := parseDShowAudioDevices(output)
			if len(devices) == 0 {
				return recorderPlan{}, fmt.Errorf("no microphone found via DirectShow. Hint: %s", windowsMicHint)
			}
			device = choosePreferredDShowDevice(devices)
		}
		return recorderPlan{
			name:     "ffmpeg",
			args:     appendWAV([]string{"-hide_banner", "-loglevel", "error", "-f", "dshow", "-i", "audio=" + device, "-ac", "1", "-ar", "48000", "-c:a", "pcm_s16le", "-y"}),
			stopMode: stopStdinQ,
			label:    "FFmpeg (DirectShow)",
			device:   device,
			hint:     windowsMicHint,
		}, nil

	case "darwin":
		if _, err := lookPath("ffmpeg"); err != nil {
			return recorderPlan{}, errors.New("FFmpeg is required for microphone recording on macOS; install FFmpeg (for example, brew install ffmpeg) and ensure it is on PATH")
		}
		input := ":default"
		displayDevice := ""
		if deviceOverride != "" {
			if strings.Contains(deviceOverride, ":") {
				input = deviceOverride
			} else {
				input = ":" + deviceOverride
			}
			displayDevice = deviceOverride
		} else {
			output, _ := listDevices("avfoundation")
			devices, sawSection := parseAVFoundationAudioDevices(output)
			if sawSection && len(devices) == 0 {
				return recorderPlan{}, fmt.Errorf("no microphone found via AVFoundation. Hint: %s", macOSMicHint)
			}
		}
		return recorderPlan{
			name:     "ffmpeg",
			args:     appendWAV([]string{"-hide_banner", "-loglevel", "error", "-f", "avfoundation", "-i", input, "-ac", "1", "-ar", "48000", "-c:a", "pcm_s16le", "-y"}),
			stopMode: stopStdinQ,
			label:    "FFmpeg (AVFoundation)",
			device:   displayDevice,
			hint:     macOSMicHint,
		}, nil

	default:
		return recorderPlan{}, fmt.Errorf("microphone recording is not supported on %s; pass an audio file instead", goos)
	}
}

func listFFmpegDevices(ctx context.Context, format string) (string, error) {
	listCtx, cancel := context.WithTimeout(ctx, deviceListTimeout)
	defer cancel()
	var cmd *exec.Cmd
	switch format {
	case "dshow":
		cmd = exec.CommandContext(listCtx, "ffmpeg", "-hide_banner", "-list_devices", "true", "-f", "dshow", "-i", "dummy")
	case "avfoundation":
		cmd = exec.CommandContext(listCtx, "ffmpeg", "-hide_banner", "-list_devices", "true", "-f", "avfoundation", "-i", "")
	default:
		return "", fmt.Errorf("unsupported device discovery format %q", format)
	}
	// FFmpeg writes device lists to stderr and exits non-zero because the dummy
	// input is not opened for capture. Return the combined output even on error.
	output, err := cmd.CombinedOutput()
	return string(output), err
}

func parseDShowAudioDevices(output string) []string {
	var devices []string
	seen := make(map[string]bool)
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" || strings.HasPrefix(name, "@device_") || seen[name] {
			return
		}
		seen[name] = true
		devices = append(devices, name)
	}

	inLegacyAudioSection := false
	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.Contains(line, "Alternative name") || strings.Contains(line, "Could not enumerate") {
			continue
		}
		// Modern FFmpeg (5.x+) tags each device line with "(audio)" or "(video)".
		if strings.Contains(line, "(audio)") {
			if match := dshowQuotedRe.FindStringSubmatch(line); len(match) == 2 {
				add(match[1])
			}
			continue
		}
		if strings.Contains(line, "DirectShow audio devices") {
			inLegacyAudioSection = true
			continue
		}
		if strings.Contains(line, "DirectShow video devices") {
			inLegacyAudioSection = false
			continue
		}
		if inLegacyAudioSection {
			if strings.Contains(line, "(none)") || strings.Contains(line, "(video)") {
				continue
			}
			if match := dshowQuotedRe.FindStringSubmatch(line); len(match) == 2 {
				add(match[1])
			}
		}
	}
	return devices
}

func choosePreferredDShowDevice(devices []string) string {
	for _, device := range devices {
		lower := strings.ToLower(device)
		if strings.Contains(lower, "stereo mix") || strings.Contains(lower, "what u hear") {
			continue
		}
		return device
	}
	if len(devices) > 0 {
		return devices[0]
	}
	return ""
}

func parseAVFoundationAudioDevices(output string) ([]string, bool) {
	var devices []string
	sawHeader := false
	inAudio := false
	for _, rawLine := range strings.Split(output, "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.Contains(line, "AVFoundation audio devices:") {
			sawHeader = true
			inAudio = true
			continue
		}
		if !inAudio {
			continue
		}
		if strings.Contains(line, "AVFoundation video devices:") || strings.Contains(line, "Error opening input") {
			break
		}
		if match := avfoundationEntryRe.FindStringSubmatch(line); len(match) == 3 {
			devices = append(devices, strings.TrimSpace(match[2]))
		}
	}
	return devices, sawHeader
}

func hasPulseAudio() bool {
	if os.Getenv("PULSE_SERVER") != "" {
		return true
	}
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" && filepath.IsAbs(dir) {
		// #nosec G703 -- checks only the fixed pulse/native socket path under XDG_RUNTIME_DIR.
		if root, err := os.OpenRoot(dir); err == nil {
			_, statErr := root.Stat(filepath.Join("pulse", "native"))
			_ = root.Close()
			if statErr == nil {
				return true
			}
		}
	}
	if _, err := os.Stat(fmt.Sprintf("/run/user/%d/pulse/native", os.Getuid())); err == nil {
		return true
	}
	return false
}
