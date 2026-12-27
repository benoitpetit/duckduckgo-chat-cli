package voice

import (
	"errors"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

func TestParseDShowAudioDevicesModernAndLegacy(t *testing.T) {
	modern := `
[dshow @ 000001] "Integrated Camera" (video)
[dshow @ 000001]   Alternative name "@device_pnp_video"
[dshow @ 000001] "Stereo Mix (Realtek Audio)" (audio)
[dshow @ 000001]   Alternative name "@device_cm_stereo"
[dshow @ 000001] "Microphone Array (Realtek Audio)" (audio)
[dshow @ 000001]   Alternative name "@device_cm_mic"
[dshow @ 000001] "Microphone Array (Realtek Audio)" (audio)
`
	got := parseDShowAudioDevices(modern)
	want := []string{"Stereo Mix (Realtek Audio)", "Microphone Array (Realtek Audio)"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("modern devices = %#v, want %#v", got, want)
	}
	if preferred := choosePreferredDShowDevice(got); preferred != "Microphone Array (Realtek Audio)" {
		t.Fatalf("preferred device = %q, want Microphone Array (Realtek Audio)", preferred)
	}

	legacy := `
[dshow @ 000002] DirectShow video devices (some may be both video and audio devices)
[dshow @ 000002]  "USB Webcam"
[dshow @ 000002] DirectShow audio devices
[dshow @ 000002]  "Headset Microphone"
[dshow @ 000002]     Alternative name
"@device_cm_headset"
`
	gotLegacy := parseDShowAudioDevices(legacy)
	wantLegacy := []string{"Headset Microphone"}
	if !reflect.DeepEqual(gotLegacy, wantLegacy) {
		t.Fatalf("legacy devices = %#v, want %#v", gotLegacy, wantLegacy)
	}

	ffmpeg9 := `
[in#0 @ 000001c2cfd379c0] "Integrated Webcam" (video)
[in#0 @ 000001c2cfd379c0]   Alternative name
"@device_pnp_\\?\usb#vid_0c45&pid_6717&mi_00"
[in#0 @ 000001c2cfd379c0] "Microphone Array (Realtek Audio)" (audio)
[in#0 @ 000001c2cfd379c0]   Alternative name
"@device_cm_{33D9A762-90C8-11D0-BD43-00A0C911CE86}\wave_{95DE0C73-CD7A-4A3D-AA11-F6A4161D53CE}"
Error opening input file dummy.
`
	gotFFmpeg9 := parseDShowAudioDevices(ffmpeg9)
	wantFFmpeg9 := []string{"Microphone Array (Realtek Audio)"}
	if !reflect.DeepEqual(gotFFmpeg9, wantFFmpeg9) {
		t.Fatalf("ffmpeg 9 devices = %#v, want %#v", gotFFmpeg9, wantFFmpeg9)
	}
}

func TestParseDShowAudioDevicesEmpty(t *testing.T) {
	output := `
[dshow @ 000001] Could not enumerate audio only devices (or none found).
[dshow @ 000001] "Integrated Camera" (video)
`
	if got := parseDShowAudioDevices(output); len(got) != 0 {
		t.Fatalf("expected no audio devices, got %#v", got)
	}
}

func TestParseAVFoundationAudioDevices(t *testing.T) {
	output := `
[AVFoundation indev @ 0x1] AVFoundation video devices:
[AVFoundation indev @ 0x1] [0] FaceTime HD Camera
[AVFoundation indev @ 0x1] AVFoundation audio devices:
[AVFoundation indev @ 0x1] [0] MacBook Pro Microphone
[AVFoundation indev @ 0x1] [1] AirPods Pro
[in#0 @ 0x2] Error opening input: Input/output error
`
	devices, sawSection := parseAVFoundationAudioDevices(output)
	if !sawSection {
		t.Fatal("expected audio section header to be detected")
	}
	want := []string{"MacBook Pro Microphone", "AirPods Pro"}
	if !reflect.DeepEqual(devices, want) {
		t.Fatalf("devices = %#v, want %#v", devices, want)
	}

	emptyOutput := `
[AVFoundation indev @ 0x1] AVFoundation video devices:
[AVFoundation indev @ 0x1] [0] FaceTime HD Camera
[AVFoundation indev @ 0x1] AVFoundation audio devices:
`
	devices, sawSection = parseAVFoundationAudioDevices(emptyOutput)
	if !sawSection || len(devices) != 0 {
		t.Fatalf("empty devices = %#v, sawSection = %v", devices, sawSection)
	}
}

func TestSelectRecorderPlanLinuxFallbacks(t *testing.T) {
	only := func(allowed ...string) func(string) (string, error) {
		set := map[string]bool{}
		for _, a := range allowed {
			set[a] = true
		}
		return func(name string) (string, error) {
			if set[name] {
				return "/usr/bin/" + name, nil
			}
			return "", exec.ErrNotFound
		}
	}

	// PipeWire takes priority over ALSA and FFmpeg.
	plan, err := selectRecorderPlan("linux", "/tmp/a.wav", "", only("pw-record", "arecord", "ffmpeg"), nil, func() bool { return true })
	if err != nil || plan.name != "pw-record" || plan.stopMode != stopSIGINT {
		t.Fatalf("expected pw-record plan, got %#v, err=%v", plan, err)
	}

	// ALSA fallback when PipeWire is absent.
	plan, err = selectRecorderPlan("linux", "/tmp/a.wav", "", only("arecord", "ffmpeg"), nil, func() bool { return true })
	if err != nil || plan.name != "arecord" || plan.stopMode != stopSIGINT {
		t.Fatalf("expected arecord plan, got %#v, err=%v", plan, err)
	}

	// FFmpeg PulseAudio fallback.
	plan, err = selectRecorderPlan("linux", "/tmp/a.wav", "", only("ffmpeg"), nil, func() bool { return true })
	if err != nil || plan.name != "ffmpeg" || plan.stopMode != stopStdinQ || plan.label != "FFmpeg (PulseAudio)" {
		t.Fatalf("expected ffmpeg pulse plan, got %#v, err=%v", plan, err)
	}

	// FFmpeg ALSA fallback when PulseAudio socket is absent.
	plan, err = selectRecorderPlan("linux", "/tmp/a.wav", "", only("ffmpeg"), nil, func() bool { return false })
	if err != nil || plan.name != "ffmpeg" || plan.stopMode != stopStdinQ || plan.label != "FFmpeg (ALSA)" {
		t.Fatalf("expected ffmpeg alsa plan, got %#v, err=%v", plan, err)
	}

	// Missing all recorders.
	if _, err := selectRecorderPlan("linux", "/tmp/a.wav", "", only(), nil, nil); err == nil {
		t.Fatal("expected error when no Linux recorder is available")
	}
}

func TestSelectRecorderPlanWindows(t *testing.T) {
	hasFFmpeg := func(string) (string, error) { return `C:\ffmpeg\bin\ffmpeg.exe`, nil }
	list := func(format string) (string, error) {
		if format != "dshow" {
			t.Fatalf("unexpected format %q", format)
		}
		return `[dshow @ 01] "Stereo Mix (Realtek)" (audio)` + "\n" + `[dshow @ 01] "Microphone Array (Realtek)" (audio)`, errors.New("exit status 1")
	}
	plan, err := selectRecorderPlan("windows", `C:\temp\a.wav`, "", hasFFmpeg, list, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if plan.name != "ffmpeg" || plan.stopMode != stopStdinQ || plan.device != "Microphone Array (Realtek)" {
		t.Fatalf("unexpected plan: %#v", plan)
	}
	wantArg := "audio=Microphone Array (Realtek)"
	found := false
	for _, arg := range plan.args {
		if arg == wantArg {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("args %v missing %q", plan.args, wantArg)
	}

	// Override skips device discovery.
	plan, err = selectRecorderPlan("windows", `C:\temp\a.wav`, "audio=USB Mic", hasFFmpeg, func(string) (string, error) {
		t.Fatal("listDevices should not run when override is set")
		return "", nil
	}, nil)
	if err != nil || plan.device != "USB Mic" {
		t.Fatalf("override plan = %#v, err=%v", plan, err)
	}

	// Missing FFmpeg returns a clear message.
	if _, err := selectRecorderPlan("windows", "", "", func(string) (string, error) { return "", exec.ErrNotFound }, list, nil); err == nil || !strings.Contains(err.Error(), "FFmpeg") {
		t.Fatalf("expected FFmpeg error, got %v", err)
	}
}

func TestSelectRecorderPlanMacOS(t *testing.T) {
	hasFFmpeg := func(string) (string, error) { return "/opt/homebrew/bin/ffmpeg", nil }
	list := func(format string) (string, error) {
		if format != "avfoundation" {
			t.Fatalf("unexpected format %q", format)
		}
		return "AVFoundation audio devices:\n[0] MacBook Pro Microphone\n", errors.New("exit status 1")
	}
	plan, err := selectRecorderPlan("darwin", "/tmp/a.wav", "", hasFFmpeg, list, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if plan.name != "ffmpeg" || plan.stopMode != stopStdinQ || plan.label != "FFmpeg (AVFoundation)" {
		t.Fatalf("unexpected plan: %#v", plan)
	}
	foundDefault := false
	for _, arg := range plan.args {
		if arg == ":default" {
			foundDefault = true
			break
		}
	}
	if !foundDefault {
		t.Fatalf("expected :default in args, got %v", plan.args)
	}

	// Override index without leading colon gets prefixed.
	plan, err = selectRecorderPlan("darwin", "/tmp/a.wav", "1", hasFFmpeg, nil, nil)
	if err != nil || plan.args[6] != ":1" {
		t.Fatalf("expected :1 input arg, got %#v, err=%v", plan, err)
	}

	// Empty AVFoundation device section returns helpful permission hint.
	_, err = selectRecorderPlan("darwin", "/tmp/a.wav", "", hasFFmpeg, func(string) (string, error) {
		return "AVFoundation audio devices:\n", nil
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "Privacy & Security") {
		t.Fatalf("expected microphone permission hint, got %v", err)
	}
}

func TestCappedBufferRetainsTail(t *testing.T) {
	buf := &cappedBuffer{max: 8}
	_, _ = buf.Write([]byte("12345"))
	_, _ = buf.Write([]byte("67890"))
	if got := buf.String(); got != "34567890" {
		t.Fatalf("cappedBuffer = %q, want 34567890", got)
	}
	_, _ = buf.Write([]byte("abcdefghijkl"))
	if got := buf.String(); got != "efghijkl" {
		t.Fatalf("cappedBuffer = %q, want efghijkl", got)
	}
}
