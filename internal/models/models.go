package models

import (
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strconv"
	"strings"

	"duckduckgo-chat-cli/internal/ui"

	"github.com/AlecAivazis/survey/v2"
	"github.com/fatih/color"
)

const (
	StatusURL        = "https://duck.ai/duckchat/v1/status"
	ChatURL          = "https://duck.ai/duckchat/v1/chat"
	StatusHeaders    = "1"
	MinChromeVersion = "115.0.5790.110"
)

type Model string
type ModelAlias string

// Definition is the single source of truth for a model exposed by the CLI.
// ID is the exact, case-sensitive identifier sent to Duck.ai.
type Definition struct {
	ID          Model
	Alias       ModelAlias
	Name        string
	Description string
	Default     bool
}

const (
	GPT6Luna      Model = "gpt-6-luna"
	GPT5Luna      Model = "gpt-5.6-luna"
	GPT54Nano     Model = "gpt-5.4-nano"
	GPT54Mini     Model = "gpt-5.4-mini"
	ClaudeHaiku   Model = "claude-haiku-4-5"
	ClaudeHaiku55 Model = "claude-haiku-5-5"
	MistralSmall  Model = "mistral-small-2603"
	GPTOSS120B    Model = "tinfoil/gpt-oss-120b"
	Gemma431B     Model = "tinfoil/gemma4-31b"

	GPT6LunaAlias      ModelAlias = "gpt-6-luna"
	GPT5LunaAlias      ModelAlias = "gpt-5.6-luna"
	GPT54NanoAlias     ModelAlias = "gpt-5.4-nano"
	GPT54MiniAlias     ModelAlias = "gpt-5.4-mini"
	ClaudeHaikuAlias   ModelAlias = "claude-haiku-4-5"
	ClaudeHaiku55Alias ModelAlias = "claude-haiku-5-5"
	MistralSmallAlias  ModelAlias = "mistral-small-4"
	GPTOSS120BAlias    ModelAlias = "gpt-oss-120b"
	Gemma431BAlias     ModelAlias = "gemma-4-31b"
)

var modelDefinitions = []Definition{
	{ID: GPT6Luna, Alias: GPT6LunaAlias, Name: "GPT-6 Luna", Description: "Duck.ai's current general-purpose model", Default: true},
	{ID: GPT5Luna, Alias: GPT5LunaAlias, Name: "GPT-5.6 Luna", Description: "Previous Luna model"},
	{ID: GPT54Nano, Alias: GPT54NanoAlias, Name: "GPT-5.4 Nano", Description: "Fast, lightweight model for everyday tasks"},
	{ID: GPT54Mini, Alias: GPT54MiniAlias, Name: "GPT-5.4 Mini", Description: "Fast general-purpose model"},
	{ID: ClaudeHaiku55, Alias: ClaudeHaiku55Alias, Name: "Claude Haiku 5.5", Description: "Anthropic's current fast conversational model"},
	{ID: ClaudeHaiku, Alias: ClaudeHaikuAlias, Name: "Claude Haiku 4.5", Description: "Anthropic's fast conversational model"},
	{ID: MistralSmall, Alias: MistralSmallAlias, Name: "Mistral Small 4", Description: "Mistral's efficient general-purpose model"},
	{ID: GPTOSS120B, Alias: GPTOSS120BAlias, Name: "GPT OSS 120B", Description: "Open-weight reasoning model"},
	{ID: Gemma431B, Alias: Gemma431BAlias, Name: "Gemma 4 31B", Description: "Open model for general conversations"},
}

var modelMap = buildModelMap()

func buildModelMap() map[ModelAlias]Model {
	result := make(map[ModelAlias]Model, len(modelDefinitions)+5)
	for _, definition := range modelDefinitions {
		result[definition.Alias] = definition.ID
		result[ModelAlias(strings.ToLower(string(definition.ID)))] = definition.ID
	}
	// Compatibility aliases from earlier releases.
	result["gpt-4o-mini"] = GPT5Luna
	result["claude-3-haiku"] = ClaudeHaiku
	result["llama"] = GPTOSS120B
	result["mixtral"] = MistralSmall
	result["o4mini"] = GPT54Mini
	return result
}

// Available returns a copy of the current model catalog.
func Available() []Definition {
	return append([]Definition(nil), modelDefinitions...)
}

// Default returns the configured default model.
func Default() Model {
	for _, definition := range modelDefinitions {
		if definition.Default {
			return definition.ID
		}
	}
	return GPT6Luna
}

// DisplayName returns the user-facing name for a canonical model ID.
func DisplayName(model Model) string {
	for _, definition := range modelDefinitions {
		if definition.ID == model {
			return definition.Name
		}
	}
	return string(model)
}

// SupportsImageInput reports whether Duck.ai currently accepts image inputs
// for this model. The capability belongs to Duck.ai's integration, which can
// differ from the underlying provider model.
func SupportsImageInput(model Model) bool {
	switch model {
	case GPT6Luna, GPT5Luna, GPT54Nano, GPT54Mini, ClaudeHaiku55, ClaudeHaiku:
		return true
	default:
		return false
	}
}

// SupportsReasoning reports whether Duck.ai exposes the Fast/Reasoning toggle for this model.
func SupportsReasoning(model Model) bool {
	switch model {
	case GPT6Luna, GPT5Luna, GPT54Mini, ClaudeHaiku55, ClaudeHaiku, Gemma431B:
		return true
	default:
		return false
	}
}

// ImageInputModel returns a Duck.ai model that can accept an image context.
// GPT-5.4 mini is the safe routing target for models without upload support.
func ImageInputModel(model Model) Model {
	if SupportsImageInput(model) {
		return model
	}
	return GPT54Mini
}

func GetModel(alias string) Model {
	if model, ok := ResolveModel(alias); ok {
		return model
	}
	return ""
}

// ResolveModel validates a model name without silently falling back to a
// different model.
func ResolveModel(alias string) (Model, bool) {
	model, ok := modelMap[ModelAlias(strings.ToLower(strings.TrimSpace(alias)))]
	return model, ok
}

func CheckChromeVersion() {
	version, err := getChromeVersion()
	if err != nil {
		color.Yellow("Warning: %v", err)
		color.Yellow("Continuing without Chrome version check...")
		return // Continue instead of panic
	}

	result, err := compareVersions(version, MinChromeVersion)
	if err != nil {
		color.Yellow("Warning: Chrome version check failed: %v", err)
		color.Yellow("Continuing without version verification...")
		return // Continue instead of panic
	}

	if result < 0 {
		color.Yellow("Warning: Chrome %s+ recommended, found %s", MinChromeVersion, version)
		color.Yellow("The application might still work, but it's recommended to upgrade Chrome")
	}
}

func compareVersions(v1, v2 string) (int, error) {
	// Clean version strings
	v1 = strings.TrimSpace(v1)
	v1 = strings.TrimPrefix(v1, "Google Chrome ")
	v1 = strings.TrimPrefix(v1, "Chromium ")

	// Remove "snap" suffix if present
	if idx := strings.Index(v1, " snap"); idx != -1 {
		v1 = v1[:idx]
	}

	v1parts := strings.Split(v1, ".")
	v2parts := strings.Split(v2, ".")

	if len(v1parts) == 0 || len(v2parts) == 0 {
		return 0, fmt.Errorf("invalid version format")
	}

	// Compare major version numbers
	v1num, err := strconv.Atoi(strings.TrimSpace(v1parts[0]))
	if err != nil {
		return 0, fmt.Errorf("invalid version: %s", v1)
	}

	v2num, err := strconv.Atoi(strings.TrimSpace(v2parts[0]))
	if err != nil {
		return 0, fmt.Errorf("invalid version: %s", v2)
	}

	if v1num > v2num {
		return 1, nil
	} else if v1num < v2num {
		return -1, nil
	}
	return 0, nil
}

func getChromeVersion() (string, error) {
	switch runtime.GOOS {
	case "windows":
		paths := []string{
			"reg query \"HKEY_CURRENT_USER\\Software\\Google\\Chrome\\BLBeacon\" /v version",
			"reg query \"HKLM\\SOFTWARE\\Wow6432Node\\Microsoft\\Windows\\CurrentVersion\\Uninstall\\Google Chrome\" /v Version",
		}

		for _, cmd := range paths {
			if output, err := exec.Command("cmd", "/C", cmd).Output(); err == nil {
				if version := extractWindowsVersion(string(output)); version != "" {
					return version, nil
				}
			}
		}
		return "", fmt.Errorf("chrome not found in Windows registry")

	case "linux":
		browsers := []string{
			"google-chrome",
			"google-chrome-stable",
			"chromium",
			"chromium-browser",
		}

		for _, browser := range browsers {
			if output, err := exec.Command(browser, "--version").Output(); err == nil {
				return strings.TrimSpace(string(output)), nil
			}
		}

		// Vérifier les chemins communs
		paths := []string{
			"/usr/bin/google-chrome",
			"/usr/bin/chromium",
			"/snap/bin/chromium",
		}

		for _, path := range paths {
			if _, err := os.Stat(path); err == nil {
				if output, err := exec.Command(path, "--version").Output(); err == nil {
					return strings.TrimSpace(string(output)), nil
				}
			}
		}

		return "", fmt.Errorf("neither Chrome nor Chromium found on system")

	case "darwin":
		paths := []string{
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Chromium.app/Contents/MacOS/Chromium",
		}

		for _, path := range paths {
			if output, err := exec.Command(path, "--version").Output(); err == nil {
				return strings.TrimSpace(string(output)), nil
			}
		}
		return "", fmt.Errorf("chrome not found on macOS")

	default:
		return "", fmt.Errorf("unsupported operating system: %s", runtime.GOOS)
	}
}

func extractWindowsVersion(output string) string {
	for _, line := range strings.Split(output, "\n") {
		if strings.Contains(line, "REG_SZ") {
			fields := strings.Fields(line)
			if len(fields) >= 3 {
				return fields[len(fields)-1]
			}
		}
	}
	return ""
}

func HandleModelChange(chat interface{}, modelArg string) ModelAlias {
	// If a model argument is provided, try to use it directly
	if modelArg != "" {
		if model, ok := ResolveModel(modelArg); ok {
			for _, definition := range modelDefinitions {
				if definition.ID == model {
					return definition.Alias
				}
			}
		}
		ui.Errorln("Invalid model choice: %s", modelArg)
		return ""
	}

	// Show an interactive menu if no argument is provided
	modelOptions := make([]string, 0, len(modelDefinitions)+1)
	for _, definition := range modelDefinitions {
		modelOptions = append(modelOptions, definition.Name)
	}
	modelOptions = append(modelOptions, "Cancel")

	currentModel := GetCurrentModel(chat)
	defaultModel := ""
	for _, definition := range modelDefinitions {
		if definition.ID == currentModel {
			defaultModel = definition.Name
			break
		}
	}
	if defaultModel == "" {
		defaultModel = modelDefinitions[0].Name
	}

	var choice string
	prompt := &survey.Select{
		Message: "Choose a new model:",
		Options: modelOptions,
		Default: defaultModel,
	}
	err := survey.AskOne(prompt, &choice, survey.WithStdio(os.Stdin, os.Stdout, os.Stderr))
	if err != nil {
		// Gracefully exit on any error, including Ctrl+C (Interrupt)
		return ""
	}

	if strings.EqualFold(choice, "cancel") {
		ui.Warningln("Model change canceled")
		return ""
	}
	for _, definition := range modelDefinitions {
		if definition.Name == choice {
			return definition.Alias
		}
	}
	return ""
}

func GetCurrentModel(chat interface{}) Model {
	v := reflect.ValueOf(chat)
	if v.Kind() == reflect.Ptr {
		v = v.Elem()
	}
	if modelField := v.FieldByName("Model"); modelField.IsValid() {
		return Model(modelField.String())
	}
	return ""
}
