package main

import (
	"context"
	"strings"
	"time"

	"duckduckgo-chat-cli/internal/command"
	"duckduckgo-chat-cli/internal/config"
	"duckduckgo-chat-cli/internal/ui"
	"duckduckgo-chat-cli/internal/voice"

	"github.com/c-bata/go-prompt"
)

func handleAudioCommand(prompt *prompt.Prompt, input string, cfg *config.Config) bool {
	fields := strings.Fields(input)
	if len(fields) == 0 || (fields[0] != "/speak" && fields[0] != "/dictate") {
		return false
	}
	parsed, err := command.Parse(input)
	if err == nil {
		err = command.ValidateChainedCommand(parsed)
	}
	if err != nil {
		ui.Errorln("%v", err)
		return true
	}

	audio := parsed.Commands[0].Args
	if fields[0] == "/dictate" && (audio == "auto-agree" || audio == "manual-agree") {
		previous := cfg.DictationAutoConsent
		cfg.DictationAutoConsent = audio == "auto-agree"
		if err := config.SaveConfig(cfg); err != nil {
			cfg.DictationAutoConsent = previous
			ui.Errorln("Save dictation consent preference: %v", err)
		} else if cfg.DictationAutoConsent {
			ui.Mutedln("DuckChat will accept Duck.ai’s first-use terms and enable dictation when needed.")
		} else {
			ui.Mutedln("DuckChat will ask you to complete any future Duck.ai dictation consent manually.")
		}
		return true
	}
	if fields[0] == "/dictate" && audio == "setup" {
		if err := voice.OpenDictationSetup(); err != nil {
			ui.Errorln("Open Duck.ai setup: %v", err)
		} else {
			ui.Mutedln("In the Duck.ai setup browser, click Dictate and accept the terms if prompted. Close the setup browser before retrying /dictate.")
		}
		return true
	}
	if fields[0] == "/speak" && audio == "" {
		return false
	}
	if fields[0] == "/speak" {
		if err := runVoiceFileCommand(audio, voice.PrepareWAV, runVoiceInProcess); err != nil {
			ui.Errorln("%v", err)
		}
		return true
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	text, err := voice.Dictate(ctx, audio, cfg.DictationAutoConsent)
	if err != nil {
		ui.Errorln("%v", err)
	} else {
		prompt.SetDraft(text)
	}
	return true
}

func runVoiceFileCommand(
	audio string,
	prepare func(context.Context, string) (string, func(), error),
	run func(context.Context, string),
) error {
	prepareCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	file, cleanup, err := prepare(prepareCtx, audio)
	cancel()
	if err != nil {
		return err
	}
	if cleanup != nil {
		defer cleanup()
	}
	run(context.Background(), file)
	return nil
}
