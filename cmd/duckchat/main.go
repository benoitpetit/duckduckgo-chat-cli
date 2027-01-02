package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"duckduckgo-chat-cli/internal/activity"
	"duckduckgo-chat-cli/internal/analytics"
	"duckduckgo-chat-cli/internal/api"
	"duckduckgo-chat-cli/internal/chat"
	"duckduckgo-chat-cli/internal/chatcontext"
	"duckduckgo-chat-cli/internal/command"
	"duckduckgo-chat-cli/internal/config"
	"duckduckgo-chat-cli/internal/dashboard"
	"duckduckgo-chat-cli/internal/models"
	"duckduckgo-chat-cli/internal/persistence"
	"duckduckgo-chat-cli/internal/tray"
	"duckduckgo-chat-cli/internal/ui"
	"duckduckgo-chat-cli/internal/update"
	"duckduckgo-chat-cli/internal/voice"

	"github.com/AlecAivazis/survey/v2"
	"github.com/c-bata/go-prompt"
	"github.com/fatih/color"
	"github.com/muesli/termenv"
	"golang.org/x/term"
)

// Version will be set at build time via ldflags
var Version = "dev"

var chatSession *chat.Chat
var cfg *config.Config
var dashboardServer *dashboard.Server
var dashboardWindow *dashboard.ChromiumWindow
var dashboardWindowMu sync.Mutex
var dashboardHistory *dashboard.HistoryStore
var dashboardActivity *activity.Hub
var cliShutdown func()
var executorMu sync.Mutex
var interactiveChild bool

const coordinatePromptColor = "#FF5555"

type trayServiceRuntime struct {
	mu                     sync.Mutex
	configured             *config.Config
	voiceStarting          bool
	voiceError             string
	voiceDone              chan struct{}
	voiceMessages          []tray.ConversationMessage
	voiceMessagesTruncated bool
	voiceOwnerID           string
	voiceResults           map[string]voiceTranscriptResult
	dashboardMu            sync.Mutex
	dashboardServer        *dashboard.Server
	dashboardHistory       *dashboard.HistoryStore
	dashboardSessions      *persistence.HistoryManager
	dashboardWindow        *dashboard.ChromiumWindow
}

type voiceTranscriptResult struct {
	messages  []tray.ConversationMessage
	truncated bool
	err       string
	finished  time.Time
}

type startupUpdateResult struct {
	info *update.UpdateInfo
	err  error
}

func startupUpdateNotice(result startupUpdateResult, debug bool) string {
	if result.err != nil {
		if debug {
			return "Update check failed: " + result.err.Error()
		}
		return ""
	}
	if result.info == nil {
		return ""
	}
	if !result.info.NeedsUpdate {
		if debug {
			return fmt.Sprintf("Update check complete: %s is current.", result.info.CurrentVersion)
		}
		return ""
	}
	if debug {
		return fmt.Sprintf("New version available: %s (current: %s). Run '/update' to update, or '/update --force' to skip confirmation.", result.info.LatestVersion, result.info.CurrentVersion)
	}
	return fmt.Sprintf("Update available: %s. Run /update to update.", result.info.LatestVersion)
}

func executePromptInputWithNotice(input string, updates <-chan startupUpdateResult, debug bool, announce func(string), execute func(string)) {
	select {
	case result, ok := <-updates:
		if ok {
			if message := startupUpdateNotice(result, debug); message != "" && announce != nil {
				announce(message)
			}
		}
	default:
	}
	if execute != nil {
		execute(input)
	}
}

// themeConsoleWriter adapts go-prompt's fixed ANSI colors to the active CLI
// palette. The theme is resolved for every redraw, so /config applies at once.
type themeConsoleWriter struct {
	prompt.ConsoleWriter
	colorEnabled bool
}

func newThemeConsoleWriter() prompt.ConsoleWriter {
	return &themeConsoleWriter{
		ConsoleWriter: prompt.NewStdoutWriter(),
		colorEnabled:  term.IsTerminal(int(os.Stdout.Fd())) && !termenv.EnvNoColor(),
	}
}

func (w *themeConsoleWriter) SetColor(fg, bg prompt.Color, bold bool) {
	if !w.colorEnabled {
		return
	}

	// Reset the previous style before applying this prompt segment's colors.
	w.WriteRawStr("\x1b[0m")
	theme := ui.CurrentTheme()
	foreground := promptPrefixForeground(theme, fg, bg, chatSession != nil && chatSession.HasNextCoordinate())
	if foreground != "" {
		writePromptRGB(w, foreground, 38)
	}
	if background := promptColorHex(theme, bg, true); background != "" {
		writePromptRGB(w, background, 48)
	}
	if bold {
		w.WriteRawStr("\x1b[1m")
	}
}

func promptPrefixForeground(theme ui.Theme, fg, bg prompt.Color, coordinatePending bool) string {
	// go-prompt uses this color pair only for the You: prefix. Highlight it
	// while a one-shot coordinate plan is waiting for the next question.
	if coordinatePending && fg == prompt.Blue && bg == prompt.DarkGray {
		return coordinatePromptColor
	}
	return promptColorHex(theme, fg, false)
}

func coordinatePromptPrefix(coordinatePending bool) (string, bool) {
	if coordinatePending {
		return "◆ You: ", true
	}
	return "", false
}

func promptColorHex(theme ui.Theme, color prompt.Color, background bool) string {
	if background {
		switch color {
		case prompt.DefaultColor:
			return ""
		case prompt.DarkGray:
			return theme.Colors.Surface
		}
	}
	switch color {
	case prompt.DefaultColor, prompt.White, prompt.LightGray:
		return theme.Colors.Foreground
	case prompt.Black:
		return "#171717"
	case prompt.DarkGray:
		return theme.Colors.Muted
	case prompt.DarkRed, prompt.Red:
		return theme.Colors.Error
	case prompt.DarkGreen, prompt.Green:
		return theme.Colors.Success
	case prompt.Brown, prompt.Yellow:
		return theme.Colors.Warning
	case prompt.DarkBlue, prompt.Blue, prompt.Purple, prompt.Fuchsia:
		return theme.Colors.Accent
	case prompt.Cyan, prompt.Turquoise:
		return theme.Colors.Info
	default:
		return theme.Colors.Foreground
	}
}

func promptScrollbarColors() (thumb, track prompt.Color) {
	return prompt.Blue, prompt.DarkGray
}

func writePromptRGB(writer prompt.ConsoleWriter, value string, channel int) {
	value = strings.TrimPrefix(value, "#")
	if len(value) != 6 {
		return
	}
	rgb, err := strconv.ParseUint(value, 16, 24)
	if err != nil {
		return
	}
	writer.WriteRawStr(fmt.Sprintf("\x1b[%d;2;%d;%d;%dm", channel, rgb>>16, (rgb>>8)&0xff, rgb&0xff))
}

// Terminal state management
var originalState *term.State

// saveTerminalState saves the current terminal state for later restoration
func saveTerminalState() error {
	fd := int(os.Stdin.Fd())
	state, err := term.GetState(fd)
	if err != nil {
		return err
	}
	originalState = state
	return nil
}

// restoreTerminalState restores the terminal to its original state
func restoreTerminalState() error {
	if originalState != nil {
		fd := int(os.Stdin.Fd())
		return term.Restore(fd, originalState)
	}
	return nil
}

func newShutdownFinalizer(stopSnapshots func(), saveConversation func() error, saveAnalytics func() error, stopAPI func() error, stopDashboard func() error, stopVoice func() error, shutdownBrowser func() error, restore func() error) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			if stopSnapshots != nil {
				stopSnapshots()
			}
			// Stop request-serving handlers before archiving state and closing the
			// shared browser, so an in-flight handler cannot start a new capture
			// after the browser has been shut down or write to the session after
			// it has been archived.
			for _, step := range []struct {
				name string
				run  func() error
			}{
				{"api", stopAPI},
				{"dashboard", stopDashboard},
				{"voice", stopVoice},
				{"conversation", saveConversation},
				{"analytics", saveAnalytics},
				{"browser", shutdownBrowser},
				{"terminal", restore},
			} {
				if step.run != nil {
					if err := step.run(); err != nil {
						ui.Warningln("Could not finalize %s: %v", step.name, err)
					}
				}
			}
		})
	}
}

func startSnapshotRecorder(store *dashboard.HistoryStore, tracker *analytics.ChatAnalytics) func() {
	if store == nil || tracker == nil {
		return func() {}
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	var once sync.Once
	go func() {
		defer close(done)
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if err := store.Save(tracker.Snapshot()); err != nil {
					ui.Warningln("Could not save dashboard snapshot: %v", err)
				}
			case <-stop:
				return
			}
		}
	}()
	return func() {
		once.Do(func() { close(stop) })
		<-done
	}
}

func refreshDashboardSettings(configured *config.Config) {
	if configured == nil {
		return
	}
	if dashboardServer != nil {
		dashboardServer.UpdateSettings(configured.Dashboard)
	}
	if dashboardHistory != nil {
		if err := dashboardHistory.SetRetentionDays(configured.Dashboard.RetentionDays); err != nil {
			ui.Warningln("Could not update dashboard history retention: %v", err)
		}
	}
	if chatSession != nil && chatSession.HistoryManager != nil {
		if err := chatSession.HistoryManager.SetRetentionDays(configured.Dashboard.RetentionDays); err != nil {
			ui.Warningln("Could not update conversation history retention: %v", err)
		}
	}
}

func handleDashboardCommand(action string) {
	if dashboardServer == nil {
		ui.Errorln("Local dashboard is not initialized.")
		return
	}
	switch action {
	case "open":
		dashboardWindowMu.Lock()
		if dashboardWindow != nil && dashboardWindow.Open() {
			_, address := dashboardServer.Status()
			dashboardWindowMu.Unlock()
			ui.AIln("Local dashboard app is already open: %s", address)
			return
		}
		dashboardWindow = nil
		dashboardWindowMu.Unlock()
		_, address := dashboardServer.Status()
		if address == "" {
			var err error
			address, err = dashboardServer.Start()
			if err != nil {
				ui.Errorln("Could not start local dashboard: %v", err)
				return
			}
			if dashboardActivity != nil {
				dashboardActivity.Publish(activity.Event{Category: "dashboard", Status: "info", Summary: "Local dashboard started"})
			}
		}
		window, err := dashboard.OpenChromiumApp(context.Background(), address)
		if err != nil {
			ui.Errorln("Could not open local dashboard app: %v", err)
			return
		}
		dashboardWindowMu.Lock()
		dashboardWindow = window
		dashboardWindowMu.Unlock()
		go func() {
			<-window.Done()
			dashboardWindowMu.Lock()
			if dashboardWindow == window {
				dashboardWindow = nil
			}
			dashboardWindowMu.Unlock()
		}()
		ui.AIln("Local dashboard opened in an app window: %s", address)
	case "on":
		if running, address := dashboardServer.Status(); running {
			ui.AIln("Local dashboard is already running: %s", address)
			return
		}
		address, err := dashboardServer.Start()
		if err != nil {
			ui.Errorln("Could not start local dashboard: %v", err)
			return
		}
		if dashboardActivity != nil {
			dashboardActivity.Publish(activity.Event{Category: "dashboard", Status: "info", Summary: "Local dashboard started"})
		}
		ui.AIln("Local dashboard: %s", address)
	case "off":
		if err := closeDashboardWindow(); err != nil {
			ui.Warningln("Could not close the dashboard app window: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := dashboardServer.Stop(ctx); err != nil {
			ui.Errorln("Could not stop local dashboard: %v", err)
			return
		}
		if dashboardActivity != nil {
			dashboardActivity.Publish(activity.Event{Category: "dashboard", Status: "info", Summary: "Local dashboard stopped"})
		}
		ui.AIln("Local dashboard stopped.")
	case "status":
		if running, address := dashboardServer.Status(); running {
			ui.AIln("Local dashboard is running: %s", address)
		} else {
			ui.Mutedln("Local dashboard is stopped.")
		}
	case "":
		ui.Mutedln("Usage: /dashboard on|off|open|status")
	default:
		ui.Errorln("Invalid dashboard action %q. Usage: /dashboard on|off|open|status", action)
	}
}

func closeDashboardWindow() error {
	dashboardWindowMu.Lock()
	window := dashboardWindow
	dashboardWindow = nil
	dashboardWindowMu.Unlock()
	if window != nil {
		return window.Close()
	}
	return nil
}

// getCommands returns the command suggestions for autocompletion
func getCommands() []prompt.Suggest {
	registry := command.GetCommandRegistry()
	commands := make([]prompt.Suggest, 0, len(registry.Commands))

	for _, name := range command.GetSupportedCommands() {
		cmd := registry.Commands[name]
		usage := strings.TrimSpace(cmd.Usage)
		if usage == "" {
			usage = cmd.Name
		}
		commands = append(commands, prompt.Suggest{
			Text:        cmd.Name,
			Description: fmt.Sprintf("%s  %s", usage, strings.TrimSpace(cmd.Description)),
		})
	}

	return commands
}

var commands = getCommands()

func completer(d prompt.Document) []prompt.Suggest {
	text := d.TextBeforeCursor()
	segment := text
	if i := strings.LastIndex(text, "&&"); i >= 0 {
		segment = strings.TrimSpace(text[i+2:])
	}

	// We only want to complete the command name, not its arguments.
	if strings.Contains(segment, " ") {
		return nil
	}

	// We only want to complete if the segment starts with a slash
	if strings.HasPrefix(segment, "/") {
		return prompt.FilterHasPrefix(commands, segment, true)
	}

	return nil
}

type cliOptions struct {
	help         bool
	version      bool
	jsonOutput   bool
	prompt       string
	promptSet    bool
	model        string
	reasoning    string
	reasoningSet bool
	noWarm       bool
	files        []string
	urls         []string
	searches     []string
}

type repeatedStringFlag []string

func (values *repeatedStringFlag) String() string {
	return strings.Join(*values, ",")
}

func (values *repeatedStringFlag) Set(value string) error {
	*values = append(*values, value)
	return nil
}

func parseCLIOptions(args []string) (cliOptions, error) {
	var options cliOptions
	flags := flag.NewFlagSet("duckchat", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var files, urls, searches repeatedStringFlag
	flags.BoolVar(&options.help, "help", false, "Show this help message")
	flags.BoolVar(&options.help, "h", false, "Show this help message")
	flags.BoolVar(&options.version, "version", false, "Show version information")
	flags.BoolVar(&options.jsonOutput, "json", false, "Output one-shot response as JSON")
	flags.StringVar(&options.prompt, "prompt", "", "Send one prompt and exit; use - to read from stdin")
	flags.StringVar(&options.model, "model", "", "Select a model for --prompt")
	flags.StringVar(&options.reasoning, "reasoning", "", "Select reasoning mode for --prompt (fast|reasoning|low|medium|high)")
	flags.BoolVar(&options.noWarm, "no-warm", false, "Bypass and do not start the background warm daemon for --prompt")
	flags.Var(&files, "file", "Add a local text, PDF, or image file as context (repeatable)")
	flags.Var(&urls, "url", "Add a web page as context (repeatable)")
	flags.Var(&searches, "search", "Add web search results as context (repeatable)")
	if err := flags.Parse(args); err != nil {
		return options, err
	}
	options.files = files
	options.urls = urls
	options.searches = searches
	if flags.NArg() != 0 {
		return options, fmt.Errorf("unexpected positional argument %q", flags.Arg(0))
	}
	options.promptSet = false
	flags.Visit(func(parsed *flag.Flag) {
		if parsed.Name == "prompt" {
			options.promptSet = true
		}
		if parsed.Name == "reasoning" {
			options.reasoningSet = true
		}
	})
	if options.model != "" && !options.promptSet {
		return options, fmt.Errorf("--model can only be used with --prompt")
	}
	if options.reasoningSet && !options.promptSet {
		return options, fmt.Errorf("--reasoning can only be used with --prompt")
	}
	if options.reasoningSet {
		reasoning, err := normalizeCLIReasoning(options.reasoning)
		if err != nil {
			return options, err
		}
		options.reasoning = reasoning
	}
	if options.jsonOutput && !options.promptSet {
		return options, fmt.Errorf("--json can only be used with --prompt")
	}
	if (len(options.files) > 0 || len(options.urls) > 0 || len(options.searches) > 0) && !options.promptSet {
		return options, fmt.Errorf("--file, --url, and --search can only be used with --prompt")
	}
	if options.promptSet && options.prompt != "-" && strings.TrimSpace(options.prompt) == "" {
		return options, fmt.Errorf("--prompt cannot be empty")
	}
	for _, path := range options.files {
		if strings.TrimSpace(path) == "" {
			return options, fmt.Errorf("--file cannot be empty")
		}
	}
	for _, rawURL := range options.urls {
		parsed, err := url.Parse(strings.TrimSpace(rawURL))
		if err != nil || parsed.Hostname() == "" || parsed.User != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return options, fmt.Errorf("--url must be an HTTP(S) URL with a host and no credentials: %q", rawURL)
		}
	}
	for _, query := range options.searches {
		if strings.TrimSpace(query) == "" {
			return options, fmt.Errorf("--search cannot be empty")
		}
	}
	if options.model != "" {
		if _, ok := models.ResolveModel(options.model); !ok {
			return options, fmt.Errorf("unknown model %q", options.model)
		}
	}
	return options, nil
}

func normalizeCLIReasoning(value string) (string, error) {
	reasoning := strings.ToLower(strings.TrimSpace(value))
	switch reasoning {
	case "fast", "reasoning", "low", "medium", "high":
		return reasoning, nil
	default:
		return "", fmt.Errorf("invalid --reasoning value %q (expected fast, reasoning, low, medium, or high)", value)
	}
}

func validateCLIReasoningForModel(model models.Model, reasoning string) error {
	switch {
	case model == models.GPT6Luna && (reasoning == "medium" || reasoning == "high"):
		return fmt.Errorf("--reasoning %s is not currently supported by %s; use fast or reasoning", reasoning, model)
	case model == models.GPTOSS120B:
		if reasoning != "reasoning" && reasoning != "low" {
			return fmt.Errorf("--reasoning %s is not supported by %s; this model always uses low reasoning (use --reasoning low or reasoning)", reasoning, model)
		}
	case !models.SupportsReasoning(model):
		if reasoning != "fast" {
			return fmt.Errorf("--reasoning %s is not supported by %s; this model has no reasoning mode (use --reasoning fast or omit it)", reasoning, model)
		}
	}
	return nil
}

func printCLIUsage(out io.Writer) {
	accent := func(value string) string { return ui.AccentColor.Sprint(value) }
	muted := func(value string) string { return ui.MutedColor.Sprint(value) }
	command := func(name, description string) string {
		return "  " + accent(fmt.Sprintf("%-20s  ", name)) + muted(description)
	}

	lines := []string{
		accent("Usage: duckchat [options]"),
		"",
		accent("Options:"),
		command("-h, --help", "Show this help message"),
		command("--version", "Show version information"),
		command("--prompt TEXT", "Send one prompt and exit; use - to read from stdin"),
		command("--model ID", "Select a model for --prompt"),
		command("--reasoning MODE", "Set --prompt reasoning (fast|reasoning|low|medium|high)"),
		command("--file PATH", "Add a local text, PDF, or image context (repeatable)"),
		command("--url URL", "Add a web page as context (repeatable)"),
		command("--search QUERY", "Add web search results as context (repeatable)"),
		command("--json", "Output one-shot response as JSON"),
		"",
		accent("Interactive chat:"),
		"  Run with no arguments to start an interactive chat.",
		"  Type /help at the You: prompt for the full command list.",
		"",
		accent("Diagnostics:"),
		command("doctor", "Check local setup and Duck.ai connectivity"),
		"  Run duckchat doctor --help for options; --network sends no prompt.",
		"",
		accent("Common chat commands:"),
		command("/model [name]", "Change the model"),
		command("/search <query>", "Search the web"),
		command("/file <path>", "Add a local file"),
		command("/url <url>", "Add a web page"),
		command("/image [idea]", "Generate an image; omit idea for guided options"),
		command("/coordinate [cancel|runs|show <run_id>]", "Coordinate models and browse saved reports"),
		command("/speak [audio-file]", "Start a voice chat"),
		command("/dictate [audio-file]", "Transcribe speech into the editable prompt"),
		command("/history", "Browse saved conversations"),
		command("/sessions [query]", "Find, organize, restore, or delete saved sessions"),
		command("/branch [name]", "Create a branch from the active conversation"),
		command("/retry [instruction]", "Regenerate the last chat answer"),
		command("/context", "Inspect, pin, and compact retained context"),
		command("/sources", "Compare, audit, and reuse source references"),
		command("/notes [action]", "Manage local notes for the active session"),
		command("/config", "Change settings"),
		command("/clear", "Start a fresh chat"),
		command("/exit", "Close the chat"),
	}
	_, _ = fmt.Fprintln(out, strings.Join(lines, "\n"))
}

func writeJSON(value any) error {
	encoder := json.NewEncoder(os.Stdout)
	return encoder.Encode(value)
}

func printOneShotError(options cliOptions, message string) {
	if options.jsonOutput {
		_ = writeJSON(map[string]string{"error": message})
		return
	}
	fmt.Fprintln(os.Stderr, "duckchat:", message)
}

func runResidentTrayService() error {
	cfg = config.Initialize()
	if !cfg.TOSAccepted {
		return fmt.Errorf("terms of service must be accepted before the tray service can start")
	}
	serviceRuntime := &trayServiceRuntime{configured: cfg}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	serviceErr := tray.RunService(ctx, tray.ServiceOptions{
		HandleAction:   serviceRuntime.handleAction,
		LoadTrayConfig: serviceRuntime.trayConfig,
		RunTray: func(ctx context.Context, dispatch tray.TrayActionDispatcher, reloads <-chan config.TrayConfig) error {
			return tray.RunTray(ctx, serviceRuntime.trayConfig(), dispatch, reloads)
		},
	})
	serviceRuntime.stopVoice()
	serviceRuntime.stopDashboard()
	if shutdownErr := chat.ShutdownBrowser(); serviceErr == nil {
		serviceErr = shutdownErr
	}
	return serviceErr
}

func (service *trayServiceRuntime) trayConfig() config.TrayConfig {
	service.mu.Lock()
	defer service.mu.Unlock()
	if service.configured == nil {
		return config.TrayConfig{}
	}
	return service.configured.Tray
}

func (service *trayServiceRuntime) handleAction(ctx context.Context, action tray.Action) (tray.Response, error) {
	switch action {
	case tray.ActionOpenTextChat:
		executable, err := os.Executable()
		if err != nil {
			return tray.Response{}, err
		}
		if err := tray.LaunchTerminal(executable, "--interactive-child"); err != nil {
			return tray.Response{}, err
		}
		return tray.Response{Message: "Text chat opened"}, nil
	case tray.ActionOpenDashboard:
		return service.openDashboard(ctx)
	case tray.ActionOpenOrShowVoice:
		return service.openOrShowVoice(ctx)
	case tray.ActionToggleVoice:
		if service.isVoiceStarting() && !voice.Active() {
			return tray.Response{VoiceActive: true, Message: "Voice chat is starting"}, nil
		}
		if err := voice.ToggleActiveVisibility(); err != nil {
			return tray.Response{}, err
		}
		return tray.Response{VoiceActive: true}, nil
	case tray.ActionMinimizeVoice:
		if err := voice.MinimizeActive(); err != nil {
			return tray.Response{}, err
		}
		return tray.Response{VoiceActive: true, Message: "Voice chat minimized to tray"}, nil
	case tray.ActionConfigureShort:
		executable, err := os.Executable()
		if err != nil {
			return tray.Response{}, err
		}
		if err := tray.LaunchTerminal(executable, "--configure-shortcuts"); err != nil {
			return tray.Response{}, err
		}
		return tray.Response{Message: "Shortcut settings opened"}, nil
	case tray.ActionReloadConfig:
		updated := config.Initialize()
		service.mu.Lock()
		previousSpeak := config.SpeakConfig{}
		if service.configured != nil {
			previousSpeak = service.configured.Speak
		}
		service.configured = updated
		cfg = updated
		service.mu.Unlock()
		service.dashboardMu.Lock()
		if service.dashboardServer != nil {
			service.dashboardServer.UpdateSettings(updated.Dashboard)
		}
		if service.dashboardHistory != nil {
			if err := service.dashboardHistory.SetRetentionDays(updated.Dashboard.RetentionDays); err != nil {
				service.dashboardMu.Unlock()
				return tray.Response{}, fmt.Errorf("update dashboard history retention: %w", err)
			}
		}
		if service.dashboardSessions != nil {
			if err := service.dashboardSessions.SetRetentionDays(updated.Dashboard.RetentionDays); err != nil {
				service.dashboardMu.Unlock()
				return tray.Response{}, fmt.Errorf("update dashboard sessions retention: %w", err)
			}
		}
		service.dashboardMu.Unlock()
		if previousSpeak.WindowWidth != updated.Speak.WindowWidth || previousSpeak.WindowHeight != updated.Speak.WindowHeight {
			if err := voice.ResizeActiveWindow(updated.Speak.WindowWidth, updated.Speak.WindowHeight); err != nil {
				return tray.Response{Error: fmt.Sprintf("voice window size could not be applied: %v", err)}, nil
			}
		}
		return tray.Response{Message: "Configuration reloaded"}, nil
	case tray.ActionVoiceStatus:
		return service.voiceStatus(tray.VoiceOwnerFromContext(ctx)), nil
	case tray.ActionVoiceTranscriptAck:
		return service.acknowledgeVoiceTranscript(tray.VoiceOwnerFromContext(ctx)), nil
	case tray.ActionQuitService:
		voice.StopActive()
		return tray.Response{Message: "DuckChat tray service is stopping"}, nil
	case tray.ActionServiceStatus:
		service.mu.Lock()
		defer service.mu.Unlock()
		if service.configured == nil {
			return tray.Response{}, nil
		}
		return tray.Response{
			TextShortcut:  service.configured.Tray.TextShortcut,
			VoiceShortcut: service.configured.Tray.VoiceShortcut,
			Speak:         &service.configured.Speak,
		}, nil
	default:
		return tray.Response{}, fmt.Errorf("unsupported tray action %q", action)
	}
}

func (service *trayServiceRuntime) isVoiceStarting() bool {
	service.mu.Lock()
	defer service.mu.Unlock()
	return service.voiceStarting
}

func (service *trayServiceRuntime) voiceStatus(ownerID string) tray.Response {
	service.mu.Lock()
	starting := service.voiceStarting
	lastError := service.voiceError
	currentOwnerID := service.voiceOwnerID
	result, hasResult := service.voiceResults[ownerID]
	service.mu.Unlock()
	active := starting || voice.Active()
	if ownerID != "" {
		ownerActive := active && currentOwnerID == ownerID
		if hasResult {
			return tray.Response{
				VoiceActive:            ownerActive,
				Error:                  result.err,
				VoiceMessages:          append([]tray.ConversationMessage(nil), result.messages...),
				VoiceMessagesTruncated: result.truncated,
			}
		}
		if !ownerActive && ownerID == currentOwnerID && lastError != "" {
			return tray.Response{Error: lastError}
		}
		return tray.Response{VoiceActive: ownerActive}
	}
	if !active && lastError != "" {
		return tray.Response{Error: lastError}
	}
	return tray.Response{VoiceActive: active}
}

func (service *trayServiceRuntime) acknowledgeVoiceTranscript(ownerID string) tray.Response {
	service.mu.Lock()
	defer service.mu.Unlock()
	delete(service.voiceResults, ownerID)
	return tray.Response{Message: "Voice transcript acknowledged"}
}

func (service *trayServiceRuntime) storeVoiceTranscriptLocked(ownerID string, result voiceTranscriptResult) {
	if ownerID == "" {
		return
	}
	if service.voiceResults == nil {
		service.voiceResults = make(map[string]voiceTranscriptResult)
	}
	if _, exists := service.voiceResults[ownerID]; !exists && len(service.voiceResults) >= 8 {
		oldestOwner := ""
		var oldest time.Time
		for candidate, pending := range service.voiceResults {
			if oldestOwner == "" || pending.finished.Before(oldest) {
				oldestOwner = candidate
				oldest = pending.finished
			}
		}
		delete(service.voiceResults, oldestOwner)
	}
	result.messages = append([]tray.ConversationMessage(nil), result.messages...)
	result.finished = time.Now()
	service.voiceResults[ownerID] = result
}

func (service *trayServiceRuntime) openOrShowVoice(ctx context.Context) (tray.Response, error) {
	if voice.Active() {
		if err := voice.RestoreActive(); err != nil && !service.isVoiceStarting() {
			return tray.Response{}, err
		}
		return tray.Response{VoiceActive: true, Message: "Voice chat is open"}, nil
	}
	service.mu.Lock()
	if service.voiceStarting {
		service.mu.Unlock()
		return tray.Response{VoiceActive: true, Message: "Voice chat is starting"}, nil
	}
	if service.configured == nil {
		service.mu.Unlock()
		return tray.Response{}, fmt.Errorf("tray service configuration is unavailable")
	}
	configuration := *service.configured
	service.voiceStarting = true
	service.voiceError = ""
	service.voiceMessages = nil
	service.voiceMessagesTruncated = false
	service.voiceOwnerID = tray.VoiceOwnerFromContext(ctx)
	ownerID := service.voiceOwnerID
	done := make(chan struct{})
	service.voiceDone = done
	service.mu.Unlock()
	voiceContext := tray.VoiceContextFromContext(ctx)
	go func() {
		defer close(done)
		chatSession = chat.InitializeSession(&configuration)
		err := voice.Run(ctx, voiceDependenciesWithContext(configuration.Speak, voiceContext, func(message tray.ConversationMessage) {
			service.mu.Lock()
			var truncated bool
			service.voiceMessages, truncated = tray.AppendVoiceTranscript(service.voiceMessages, message)
			service.voiceMessagesTruncated = service.voiceMessagesTruncated || truncated
			service.mu.Unlock()
		}), voice.ChromiumOpener{Settings: configuration.Speak})
		if shutdownErr := chat.ShutdownBrowser(); err == nil {
			err = shutdownErr
		}
		service.mu.Lock()
		service.voiceStarting = false
		service.voiceDone = nil
		if err != nil {
			service.voiceError = err.Error()
		} else {
			service.voiceError = ""
		}
		service.storeVoiceTranscriptLocked(ownerID, voiceTranscriptResult{
			messages:  service.voiceMessages,
			truncated: service.voiceMessagesTruncated,
			err:       service.voiceError,
		})
		service.voiceMessages = nil
		service.voiceMessagesTruncated = false
		service.mu.Unlock()
	}()
	return tray.Response{VoiceActive: true, VoiceSessionStarted: true, Message: "Voice chat is starting"}, nil
}

func (service *trayServiceRuntime) openDashboard(ctx context.Context) (tray.Response, error) {
	service.dashboardMu.Lock()
	defer service.dashboardMu.Unlock()
	if service.dashboardWindow != nil && service.dashboardWindow.Open() {
		return tray.Response{Message: "Dashboard is already open"}, nil
	}
	service.dashboardWindow = nil

	service.mu.Lock()
	if service.configured == nil {
		service.mu.Unlock()
		return tray.Response{}, fmt.Errorf("tray service configuration is unavailable")
	}
	configuration := *service.configured
	service.mu.Unlock()

	address := ""
	startedHere := false
	if service.dashboardServer != nil {
		_, address = service.dashboardServer.Status()
		if address == "" {
			var err error
			address, err = service.dashboardServer.Start()
			if err != nil {
				return tray.Response{}, err
			}
		}
	} else {
		configuredAddress := fmt.Sprintf("http://127.0.0.1:%d", configuration.Dashboard.Port)
		if dashboardAvailable(ctx, configuredAddress) {
			address = configuredAddress
		} else {
			service.dashboardHistory = dashboard.NewHistoryStore(config.DashboardHistoryPath(), configuration.Dashboard.RetentionDays)
			service.dashboardSessions = persistence.NewHistoryManager(configuration.ExportDir)
			if err := service.dashboardSessions.SetRetentionDays(configuration.Dashboard.RetentionDays); err != nil {
				service.dashboardHistory = nil
				service.dashboardSessions = nil
				return tray.Response{}, err
			}
			server := dashboard.NewServer(dashboard.Dependencies{
				History:  service.dashboardHistory,
				Sessions: service.dashboardSessions,
				Commands: command.GetCommandRegistry,
				Config:   configuration.Dashboard,
				Analyze:  chat.NewDashboardAnalyzer(&configuration).Analyze,
				Activity: activity.NewHub(),
			})
			var err error
			address, err = server.Start()
			if err != nil {
				service.dashboardHistory = nil
				service.dashboardSessions = nil
				return tray.Response{}, err
			}
			service.dashboardServer = server
			startedHere = true
		}
	}

	window, err := dashboard.OpenChromiumApp(ctx, address)
	if err != nil {
		if startedHere {
			stopCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = service.dashboardServer.Stop(stopCtx)
			cancel()
			service.dashboardServer = nil
			service.dashboardHistory = nil
			service.dashboardSessions = nil
		}
		return tray.Response{}, err
	}
	service.dashboardWindow = window
	go func() {
		<-window.Done()
		service.dashboardMu.Lock()
		if service.dashboardWindow == window {
			service.dashboardWindow = nil
		}
		service.dashboardMu.Unlock()
	}()
	return tray.Response{Message: "Dashboard opened"}, nil
}

func dashboardAvailable(ctx context.Context, address string) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address+"/api/settings", nil)
	if err != nil {
		return false
	}
	client := http.Client{
		Timeout: 1200 * time.Millisecond,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	response, err := client.Do(request)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusOK && strings.HasPrefix(response.Header.Get("Content-Type"), "application/json") {
		return true
	}
	if response.StatusCode != http.StatusUnauthorized {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 256))
	return err == nil && strings.Contains(string(body), "authentication required")
}

func (service *trayServiceRuntime) stopDashboard() {
	service.dashboardMu.Lock()
	window := service.dashboardWindow
	server := service.dashboardServer
	service.dashboardWindow = nil
	service.dashboardServer = nil
	service.dashboardHistory = nil
	service.dashboardSessions = nil
	service.dashboardMu.Unlock()
	if window != nil {
		_ = window.Close()
	}
	if server != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = server.Stop(ctx)
		cancel()
	}
}

func (service *trayServiceRuntime) stopVoice() {
	voice.StopActive()
	service.mu.Lock()
	done := service.voiceDone
	service.mu.Unlock()
	if done != nil {
		<-done
	}
}

func synchronizeTraySettings(configured config.Config) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	status, err := tray.Send(ctx, tray.ActionServiceStatus)
	if err != nil {
		return fmt.Errorf("read tray service configuration: %w", err)
	}
	if status.Error != "" {
		return fmt.Errorf("read tray service configuration: %s", status.Error)
	}
	if traySettingsMatch(status, configured) {
		return nil
	}
	response, err := tray.Send(ctx, tray.ActionReloadConfig)
	if err != nil {
		return fmt.Errorf("reload tray service configuration: %w", err)
	}
	if response.Error != "" {
		return fmt.Errorf("reload tray service configuration: %s", response.Error)
	}
	status, err = tray.Send(ctx, tray.ActionServiceStatus)
	if err != nil {
		return fmt.Errorf("verify tray service configuration: %w", err)
	}
	if status.Error != "" {
		return fmt.Errorf("verify tray service configuration: %s", status.Error)
	}
	if !traySettingsMatch(status, configured) {
		return fmt.Errorf("tray service is still using different settings after reload")
	}
	return nil
}

func traySettingsMatch(status tray.Response, configured config.Config) bool {
	return status.TextShortcut == configured.Tray.TextShortcut &&
		status.VoiceShortcut == configured.Tray.VoiceShortcut &&
		status.Speak != nil && *status.Speak == configured.Speak
}

func traySettingsChanged(previousTray config.TrayConfig, previousSpeak config.SpeakConfig, current config.Config) bool {
	return previousTray != current.Tray || previousSpeak != current.Speak
}

func voiceDependencies(settings config.SpeakConfig) voice.Dependencies {
	return voice.Dependencies{
		Proof:      voice.CurrentProofProvider{},
		Signaling:  &voice.DuckAIClient{HTTPClient: http.DefaultClient, BaseURL: "https://duck.ai"},
		Speak:      settings,
		OnMinimize: voice.MinimizeActive,
		OnSessionTerminated: func() {
			ui.Warningln("\nVoice chat ended due to inactivity.")
			ui.Mutedln("Choose Try again in the voice window to reconnect, or Close to return here.")
		},
	}
}

func voiceConversationMessages(messages []tray.ConversationMessage) []voice.ConversationMessage {
	converted := make([]voice.ConversationMessage, 0, len(messages))
	for _, message := range messages {
		converted = append(converted, voice.ConversationMessage{ID: message.ID, Role: message.Role, Content: message.Content, Omitted: message.Omitted})
	}
	return converted
}

func voiceDependenciesWithContext(settings config.SpeakConfig, messages []tray.ConversationMessage, onTranscript func(tray.ConversationMessage)) voice.Dependencies {
	voiceMessages := voiceConversationMessages(messages)
	dependencies := voiceDependencies(settings)
	dependencies.Context = voiceMessages
	if onTranscript != nil {
		dependencies.OnTranscript = func(message voice.ConversationMessage) {
			onTranscript(tray.ConversationMessage{ID: message.ID, Role: message.Role, Content: message.Content, Omitted: message.Omitted})
		}
	}
	return dependencies
}

func runVoiceInProcess(ctx context.Context, audioFile string) {
	var messages []chat.Message
	if chatSession != nil {
		messages = chatSession.Messages
	}
	var voiceMessages []tray.ConversationMessage
	var voiceMessagesMu sync.Mutex
	voiceMessagesTruncated := false
	dependencies := voiceDependenciesWithContext(cfg.Speak, voiceContextForChat(messages), func(message tray.ConversationMessage) {
		voiceMessagesMu.Lock()
		defer voiceMessagesMu.Unlock()
		var truncated bool
		voiceMessages, truncated = tray.AppendVoiceTranscript(voiceMessages, message)
		voiceMessagesTruncated = voiceMessagesTruncated || truncated
	})
	if err := voice.Run(ctx, dependencies, voice.ChromiumOpener{Settings: cfg.Speak, AudioFile: audioFile}); err != nil {
		ui.Errorln("Voice session failed: %v", err)
	}
	voiceMessagesMu.Lock()
	completedMessages := append([]tray.ConversationMessage(nil), voiceMessages...)
	transcriptsTruncated := voiceMessagesTruncated
	voiceMessagesMu.Unlock()
	if err := mergeVoiceTranscript(chatSession, completedMessages); err != nil {
		ui.Warningln("Voice messages were added to the current chat but could not be saved: %v", err)
	}
	if transcriptsTruncated {
		ui.Warningln("Some voice turns were omitted because the session transcript reached its safety limit.")
	}
}

// mergeVoiceTranscript adds only finalized user/assistant text to the active saved chat.
func mergeVoiceTranscript(session *chat.Chat, messages []tray.ConversationMessage) error {
	if session == nil {
		return nil
	}
	if len(messages) == 0 {
		return nil
	}
	for _, message := range messages {
		if (message.Role != "user" && message.Role != "assistant") || strings.TrimSpace(message.Content) == "" {
			continue
		}
		transcript := chat.Message{Role: message.Role, Content: message.Content, Timestamp: time.Now()}
		session.Messages = append(session.Messages, transcript)
		if session.Analytics != nil {
			session.Analytics.RecordMessage(message.Role, len(message.Content))
		}
		if session.Display != nil {
			if message.Role == "user" {
				session.Display.RecordUser(message.Content)
			} else {
				session.Display.RecordAssistant(models.DisplayName(session.Model), message.Content)
			}
		}
	}
	return session.SaveCurrentSession()
}

func mergeVoiceTranscriptWithWarning(messages []tray.ConversationMessage, truncated bool) bool {
	if err := mergeVoiceTranscript(chatSession, messages); err != nil {
		ui.Warningln("Voice messages were added to the current chat but could not be saved: %v", err)
		return false
	}
	if truncated {
		ui.Warningln("Some voice turns were omitted because the session transcript reached its safety limit.")
	}
	return true
}

func acknowledgeVoiceTranscript(ownerID string) {
	response, err := tray.AcknowledgeVoiceTranscript(context.Background(), ownerID)
	if err != nil {
		ui.Warningln("Voice messages were saved, but the tray could not release its transcript copy: %v", err)
	} else if response.Error != "" {
		ui.Warningln("Voice messages were saved, but the tray could not release its transcript copy: %s", response.Error)
	}
}

func runSpeakCommand() {
	executable, err := os.Executable()
	if err != nil {
		ui.Warningln("Tray service is unavailable; starting voice chat in this CLI: %v", err)
		runVoiceInProcess(context.Background(), "")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	err = tray.EnsureService(ctx, executable)
	cancel()
	if err != nil {
		ui.Warningln("Tray service is unavailable; starting voice chat in this CLI: %v", err)
		runVoiceInProcess(context.Background(), "")
		return
	}
	if cfg == nil {
		cfg = config.Initialize()
	}
	if err := synchronizeTraySettings(*cfg); err != nil {
		ui.Errorln("Voice session failed: could not synchronize tray settings: %v", err)
		return
	}
	ownerID, err := newVoiceOwnerID()
	if err != nil {
		ui.Errorln("Voice session failed: could not create a session owner: %v", err)
		return
	}
	var messages []chat.Message
	if chatSession != nil {
		messages = chatSession.Messages
	}
	startResponse, err := tray.SendVoiceSession(context.Background(), ownerID, voiceContextForChat(messages))
	if err != nil {
		ui.Errorln("Voice session failed: could not contact the tray service: %v", err)
		return
	}
	if startResponse.Error != "" {
		ui.Errorln("Voice session failed: %s", startResponse.Error)
		return
	}
	if !startResponse.VoiceSessionStarted {
		return
	}
	for {
		status, err := tray.SendVoiceStatus(context.Background(), ownerID)
		if err != nil {
			if endpoint, endpointErr := tray.EndpointPath(); endpointErr == nil {
				if _, statErr := os.Stat(endpoint); os.IsNotExist(statErr) {
					return
				}
			}
			ui.Errorln("Could not check the voice session: %v", err)
			return
		}
		if status.Error != "" {
			if mergeVoiceTranscriptWithWarning(status.VoiceMessages, status.VoiceMessagesTruncated) {
				acknowledgeVoiceTranscript(ownerID)
			}
			ui.Errorln("Voice session failed: %s", status.Error)
			return
		}
		if !status.VoiceActive {
			if mergeVoiceTranscriptWithWarning(status.VoiceMessages, status.VoiceMessagesTruncated) {
				acknowledgeVoiceTranscript(ownerID)
			}
			return
		}
		time.Sleep(400 * time.Millisecond)
	}
}

func newVoiceOwnerID() (string, error) {
	var identifier [16]byte
	if _, err := rand.Read(identifier[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(identifier[:]), nil
}

func voiceContextForChat(messages []chat.Message) []tray.ConversationMessage {
	contextMessages := make([]tray.ConversationMessage, 0, len(messages))
	for _, message := range messages {
		if message.Role != "user" && message.Role != "assistant" {
			continue
		}
		contextMessages = append(contextMessages, tray.ConversationMessage{Role: message.Role, Content: message.Content})
	}
	return tray.BoundVoiceContext(contextMessages)
}

func runShortcutConfiguration() {
	cfg = config.Initialize()
	if !config.AcceptTermsOfService(cfg) {
		ui.Warningln("You must accept the terms to use this app. Exiting.")
		return
	}
	if !config.HandleShortcutConfiguration(cfg) {
		return
	}
	response, err := tray.Send(context.Background(), tray.ActionReloadConfig)
	if err != nil || response.Error != "" {
		if err != nil {
			ui.Warningln("Shortcuts were saved, but the tray service could not reload them: %v", err)
		} else {
			ui.Warningln("Shortcuts were saved, but the tray service could not reload them: %s", response.Error)
		}
	}
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--dictate" {
		if len(os.Args) != 3 || strings.TrimSpace(os.Args[2]) == "" {
			fmt.Fprintln(os.Stderr, "usage: duckchat --dictate <audio-file>")
			os.Exit(2)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 7*time.Minute)
		settings, _, err := config.ReadOnlyDiagnosticsConfig()
		var transcript string
		if err == nil {
			transcript, err = voice.Dictate(ctx, os.Args[2], settings.DictationAutoConsent)
		}
		cancel()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if err := writeJSON(map[string]string{"text": transcript}); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "doctor" {
		os.Exit(runDoctor(os.Args[2:], os.Stdout, os.Stderr))
	}
	if len(os.Args) == 2 {
		switch os.Args[1] {
		case "--tray-service":
			if err := runResidentTrayService(); err != nil {
				fmt.Fprintln(os.Stderr, "duckchat tray service:", err)
				os.Exit(1)
			}
			return
		case "--serve-stdio":
			os.Exit(runServeStdio())
		case "--serve-unix":
			os.Exit(runServeUnix())
		case "--warm-stop":
			if err := stopWarmDaemon(); err != nil {
				fmt.Fprintln(os.Stderr, "duckchat:", err)
				os.Exit(1)
			}
			return
		case "--interactive-child":
			interactiveChild = true
			runInteractive()
			return
		case "--configure-shortcuts":
			runShortcutConfiguration()
			return
		}
	}
	options, err := parseCLIOptions(os.Args[1:])
	if err != nil {
		if slices.Contains(os.Args[1:], "--json") {
			_ = writeJSON(map[string]string{"error": err.Error()})
		} else {
			fmt.Fprintln(os.Stderr, "duckchat:", err)
			printCLIUsage(os.Stderr)
		}
		os.Exit(2)
	}
	if options.help {
		printCLIUsage(os.Stdout)
		return
	}
	if options.version {
		fmt.Printf("DuckDuckGo AI Chat CLI version %s\n", Version)
		return
	}
	if options.promptSet {
		os.Exit(runOneShot(options))
	}
	runInteractive()
}

func runOneShot(options cliOptions) int {
	// Keep machine-readable response text on stdout and initialization/errors on stderr.
	color.Output = os.Stderr
	if options.jsonOutput {
		color.Output = io.Discard
		ui.SetSpinnerDisabled(true)
	}
	color.NoColor = true
	if options.prompt != "-" && strings.TrimSpace(options.prompt) == "" {
		printOneShotError(options, "prompt is empty")
		return 2
	}

	cfg = config.Initialize()
	if !cfg.TOSAccepted && !term.IsTerminal(int(os.Stdin.Fd())) {
		printOneShotError(options, "accept the terms in interactive mode before using --prompt")
		return 1
	}
	if !config.AcceptTermsOfService(cfg, survey.WithStdio(os.Stdin, os.Stderr, os.Stderr)) {
		printOneShotError(options, "terms of service were not accepted")
		return 1
	}
	promptText := options.prompt
	if promptText == "-" {
		content, err := io.ReadAll(os.Stdin)
		if err != nil {
			printOneShotError(options, "could not read prompt from stdin: "+err.Error())
			return 1
		}
		promptText = strings.TrimSpace(string(content))
	}
	if strings.TrimSpace(promptText) == "" {
		printOneShotError(options, "prompt is empty")
		return 2
	}

	model := models.GetModel(cfg.DefaultModel)
	if options.model != "" {
		model, _ = models.ResolveModel(options.model)
	}
	if options.reasoningSet {
		if err := validateCLIReasoningForModel(model, options.reasoning); err != nil {
			printOneShotError(options, err.Error())
			return 2
		}
	}
	preparedContext, err := chat.PrepareOneShotContext(context.Background(), options.files, options.urls, options.searches, cfg)
	if err != nil {
		printOneShotError(options, err.Error())
		return 1
	}
	useWarmDaemon := !options.noWarm &&
		os.Getenv("DUCKCHAT_NO_WARM") != "1" &&
		len(options.files) == 0 &&
		len(options.urls) == 0 &&
		len(options.searches) == 0 &&
		len(preparedContext.Images) == 0
	if useWarmDaemon {
		streamed := false
		var onDelta func(string)
		if !options.jsonOutput {
			onDelta = func(chunk string) {
				streamed = true
				_, _ = os.Stdout.WriteString(chunk)
			}
		}
		if warmResp, used, warmErr := tryWarmOneShot(promptText, model, options.reasoning, onDelta); used {
			if warmErr != nil {
				if streamed {
					fmt.Fprintln(os.Stdout)
				}
				printOneShotError(options, warmErr.Error())
				return 1
			}
			if warmResp == "" && !streamed {
				printOneShotError(options, "received an empty response")
				return 1
			}
			if options.jsonOutput {
				if err := writeJSON(map[string]string{"response": warmResp, "model": string(model)}); err != nil {
					fmt.Fprintln(os.Stderr, "duckchat: could not write JSON response:", err)
					return 1
				}
			} else if streamed {
				if !strings.HasSuffix(warmResp, "\n") {
					fmt.Fprintln(os.Stdout)
				}
			} else {
				fmt.Println(warmResp)
			}
			return 0
		}
		spawnWarmDaemonAsync()
	}
	chatSession = chat.NewChat("", "", "", "", model, cfg)
	if options.reasoning != "" {
		chatSession.SetReasoningEffort(options.reasoning)
	}
	chatSession.QueueImageAttachments(preparedContext.Images)
	defer func() {
		if err := chat.ShutdownBrowser(); err != nil {
			ui.Warningln("Could not shut down browser: %v", err)
		}
	}()
	var response string
	coldStreamed := false
	if !options.jsonOutput && len(options.files) == 0 && len(options.urls) == 0 && len(options.searches) == 0 && len(preparedContext.Images) == 0 {
		response, err = chat.ProcessInputContextStream(context.Background(), chatSession, promptText, cfg, func(chunk string) error {
			clean := chat.StripProviderCitationTokens(chunk)
			if clean != "" {
				coldStreamed = true
				_, _ = os.Stdout.WriteString(clean)
			}
			return nil
		})
	} else {
		response, err = chat.ProcessInputContextWithContext(context.Background(), chatSession, preparedContext.Text, promptText, cfg, preparedContext.Sources)
	}
	if err != nil {
		if coldStreamed {
			fmt.Fprintln(os.Stdout)
		}
		printOneShotError(options, err.Error())
		return 1
	}
	if response == "" && !coldStreamed {
		printOneShotError(options, "received an empty response")
		return 1
	}
	if err := chatSession.SaveCurrentSession(); err != nil {
		printOneShotError(options, "could not save conversation: "+err.Error())
		return 1
	}
	if options.jsonOutput {
		if err := writeJSON(map[string]string{"response": response, "model": string(model)}); err != nil {
			fmt.Fprintln(os.Stderr, "duckchat: could not write JSON response:", err)
			return 1
		}
	} else if coldStreamed {
		if !strings.HasSuffix(response, "\n") {
			fmt.Fprintln(os.Stdout)
		}
	} else {
		fmt.Println(response)
	}
	return 0
}

func runInteractive() {
	// Save the terminal state at startup
	if err := saveTerminalState(); err != nil {
		ui.Warningln("Warning: Could not save terminal state: %v", err)
		// Continue execution even if we can't save state
	}

	// Ensure terminal state is restored when main function exits
	defer func() {
		if err := restoreTerminalState(); err != nil {
			ui.Warningln("Warning: Could not restore terminal state: %v", err)
		}
	}()

	cfg = config.Initialize()
	if ui.DebugEnabled() {
		ui.Systemln("Welcome to DuckDuckGo AI Chat CLI!")
	} else {
		model := models.GetModel(cfg.DefaultModel)
		ui.Systemln("DuckDuckGo AI Chat CLI · %s", models.DisplayName(model))
		ui.Mutedln("%s", startupHelpLine())
	}
	models.CheckChromeVersion()

	if !config.AcceptTermsOfService(cfg) {
		ui.Warningln("You must accept the terms to use this app. Exiting.")
		return
	}
	chat.PrewarmBrowserAsync()
	if !interactiveChild {
		if executable, err := os.Executable(); err != nil {
			ui.Warningln("Tray service could not start: %v", err)
		} else {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			err := tray.EnsureService(ctx, executable)
			cancel()
			if err != nil {
				ui.Warningln("Tray service could not start: %v", err)
			} else if err := synchronizeTraySettings(*cfg); err != nil {
				ui.Warningln("Tray settings could not be synchronized: %v", err)
			}
		}
	}

	dashboardActivity = activity.NewHub()
	dashboardActivity.SetConversationContentEnabled(cfg.Dashboard.ShowConversationContent)
	chatSession = chat.InitializeSession(cfg)
	if term.IsTerminal(int(os.Stdout.Fd())) {
		chatSession.Display = chat.NewConversationView(
			"DuckDuckGo AI Chat CLI · "+models.DisplayName(chatSession.Model),
			startupHelpLine(), cfg.Appearance.FrameResponses,
		)
		ui.SetPanelRecorder(chatSession.Display.RecordPanel)
	}
	chatSession.Activity = dashboardActivity
	dashboardActivity.Publish(activity.Event{Category: "session", Status: "info", Summary: "CLI session started", Model: string(chatSession.Model)})
	dashboardHistory = dashboard.NewHistoryStore(config.DashboardHistoryPath(), cfg.Dashboard.RetentionDays)
	if err := dashboardHistory.SetRetentionDays(cfg.Dashboard.RetentionDays); err != nil {
		ui.Warningln("Could not apply dashboard history retention: %v", err)
	}
	if chatSession.HistoryManager != nil {
		if err := chatSession.HistoryManager.SetRetentionDays(cfg.Dashboard.RetentionDays); err != nil {
			ui.Warningln("Could not apply conversation history retention: %v", err)
		}
	}
	if err := dashboardHistory.Save(chatSession.Analytics.Snapshot()); err != nil {
		ui.Warningln("Could not save initial dashboard snapshot: %v", err)
	}
	stopSnapshots := startSnapshotRecorder(dashboardHistory, chatSession.Analytics)
	dashboardServer = dashboard.NewServer(dashboard.Dependencies{
		Analytics: chatSession.Analytics,
		History:   dashboardHistory,
		Sessions:  chatSession.HistoryManager,
		Commands:  command.GetCommandRegistry,
		Config:    cfg.Dashboard,
		Analyze:   chat.NewDashboardAnalyzer(cfg).Analyze,
		Activity:  dashboardActivity,
	})
	cliShutdown = newShutdownFinalizer(
		stopSnapshots,
		chatSession.SaveCurrentSession,
		func() error { return dashboardHistory.Save(chatSession.Analytics.Snapshot()) },
		func() error {
			if api.IsRunning() {
				api.StopServer()
			}
			return nil
		},
		func() error {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			windowErr := closeDashboardWindow()
			serverErr := dashboardServer.Stop(ctx)
			if windowErr != nil {
				return windowErr
			}
			return serverErr
		},
		func() error {
			voice.StopActive()
			return nil
		},
		chat.ShutdownBrowser,
		restoreTerminalState,
	)
	if cfg.Dashboard.Autostart {
		if address, err := dashboardServer.Start(); err != nil {
			ui.Warningln("Local dashboard could not start: %v", err)
		} else {
			dashboardActivity.Publish(activity.Event{Category: "dashboard", Status: "info", Summary: "Local dashboard started"})
			ui.Debugln("Local dashboard started: %s", address)
		}
	}

	if cfg.API.Enabled && cfg.API.Autostart {
		api.StartServer(chatSession, cfg, cfg.API.Port)
	}

	// Keep background update checks away from the terminal while go-prompt is
	// drawing the prompt and its completion menu. The result is shown only when
	// a submitted command has returned control to the executor.
	startupUpdateResults := make(chan startupUpdateResult, 1)
	if ui.DebugEnabled() {
		ui.Debugln("Checking for updates in background")
	}
	go func() {
		info, err := update.CheckForUpdatesAtStartup(Version)
		startupUpdateResults <- startupUpdateResult{info: info, err: err}
	}()

	if ui.DebugEnabled() {
		if cfg.ShowMenu {
			chat.PrintWelcomeMessage()
		} else {
			chat.PrintCommands()
		}
	} else if cfg.ShowMenu {
		chat.PrintWelcomeMessage()
	}

	// Handle interrupts only after the shared finalizer exists.
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigChan)
	go func() {
		for range sigChan {
			if chatSession != nil && chatSession.CancelCurrentRequest() {
				ui.Warningln("\nRequest canceled.")
				continue
			}
			voice.StopActive()
			executorMu.Lock()
			ui.Warningln("\nReceived interrupt. Exiting gracefully.")
			if chatSession != nil {
				chatSession.ShowSessionStats()
			}
			if dashboardActivity != nil {
				dashboardActivity.Publish(activity.Event{Category: "session", Status: "info", Summary: "CLI session stopping"})
			}
			if cliShutdown != nil {
				cliShutdown()
			}
			os.Exit(0)
		}
	}()

	scrollbarThumbColor, scrollbarTrackColor := promptScrollbarColors()
	var p *prompt.Prompt
	p = prompt.New(
		func(input string) {
			if handleAudioCommand(p, input, cfg) {
				return
			}
			executePromptInputWithNotice(input, startupUpdateResults, ui.DebugEnabled(), func(message string) {
				ui.Mutedln("%s", message)
			}, executor)
		},
		completer,
		prompt.OptionWriter(newThemeConsoleWriter()),
		prompt.OptionMaxSuggestion(8),
		prompt.OptionCompactPaste(),
		prompt.OptionInitialBufferText("/"),
		prompt.OptionResizeCallback(func(size *prompt.WinSize) {
			if chatSession != nil && chatSession.Display != nil && size != nil {
				chatSession.Display.SetHeader("DuckDuckGo AI Chat CLI · " + models.DisplayName(chatSession.Model))
				chatSession.Display.SetFramed(cfg.Appearance.FrameResponses)
				width := int(size.Col)
				if width <= 0 {
					width = 80
				}
				chatSession.Display.Redraw(width)
			}
		}),
		prompt.OptionShowCompletionAtStart(),
		prompt.OptionTitle("duckduckgo-chat-cli"),
		prompt.OptionPrefix("You: "),
		prompt.OptionLivePrefix(func() (string, bool) {
			return coordinatePromptPrefix(chatSession != nil && chatSession.HasNextCoordinate())
		}),
		prompt.OptionPrefixTextColor(prompt.Blue),
		prompt.OptionPrefixBackgroundColor(prompt.DarkGray),
		prompt.OptionInputTextColor(prompt.LightGray),
		prompt.OptionInputBGColor(prompt.DarkGray),
		prompt.OptionSuggestionTextColor(prompt.LightGray),
		prompt.OptionSuggestionBGColor(prompt.DarkGray),
		prompt.OptionSelectedSuggestionTextColor(prompt.Black),
		prompt.OptionSelectedSuggestionBGColor(prompt.Blue),
		prompt.OptionDescriptionTextColor(prompt.LightGray),
		prompt.OptionDescriptionBGColor(prompt.DarkGray),
		prompt.OptionSelectedDescriptionTextColor(prompt.Black),
		prompt.OptionSelectedDescriptionBGColor(prompt.Blue),
		prompt.OptionPreviewSuggestionTextColor(prompt.Turquoise),
		prompt.OptionPreviewSuggestionBGColor(prompt.DarkGray),
		prompt.OptionScrollbarThumbColor(scrollbarThumbColor),
		prompt.OptionScrollbarBGColor(scrollbarTrackColor),
	)
	ui.SetIssueHelpEnabled(true)
	p.Run()
	ui.SetPanelRecorder(nil)
	ui.SetIssueHelpEnabled(false)
	if dashboardActivity != nil {
		dashboardActivity.Publish(activity.Event{Category: "session", Status: "info", Summary: "CLI session stopping"})
	}
	if cliShutdown != nil {
		cliShutdown()
	}

}

func startupHelpLine() string {
	return "/help · /model · /search · /image · /issue · /exit"
}

func executor(input string) {
	executorMu.Lock()
	defer executorMu.Unlock()
	if input == "" {
		return
	}
	if chatSession != nil && chatSession.Display != nil {
		chatSession.Display.RecordUser(input)
	}
	if strings.HasPrefix(strings.TrimSpace(input), "/") {
		input = strings.TrimSpace(input)
	}
	if input == "" {
		return
	}
	var commandActivity activity.Event
	commandName := ""
	if dashboardActivity != nil && strings.HasPrefix(strings.TrimSpace(input), "/") {
		commandName = strings.Fields(strings.TrimSpace(input))[0]
		commandActivity = dashboardActivity.Publish(activity.Event{Category: "command", Status: "started", Summary: "Command " + commandName + " started"})
		defer func() {
			dashboardActivity.Publish(activity.Event{Category: "command", Status: "completed", Summary: "Command " + commandName + " completed", OperationID: commandActivity.OperationID})
		}()
	}
	if !strings.HasPrefix(strings.TrimSpace(input), "/") {
		if cfg.ConfirmLongInput && shouldConfirmLongInput(input) && !confirmSendMessage(input) {
			ui.Warningln("Message not sent.")
			return
		}
		chat.ProcessInput(chatSession, input, cfg)
		return
	}

	// Track command usage
	if strings.HasPrefix(input, "/") {
		commandName := strings.Fields(input)[0]
		if chatSession != nil && chatSession.Analytics != nil {
			chatSession.Analytics.RecordCommand(commandName)
		}
	}

	chainedCmd, err := command.Parse(input)
	if err != nil {
		ui.Errorln("Error parsing command: %v", err)
		return
	}
	for _, parsedCommand := range chainedCmd.Commands {
		if err := command.ValidateCommand(parsedCommand); err != nil {
			ui.Errorln("Invalid command: %v", err)
			return
		}
	}
	if err := command.ValidateChainedCommand(chainedCmd); err != nil {
		ui.Errorln("Invalid command chain: %v", err)
		return
	}
	if len(chainedCmd.Commands) == 1 && chainedCmd.Commands[0].Type == "/exit" {
		if chainedCmd.Prompt != "" {
			ui.Errorln("Invalid command: /exit does not accept a prompt")
			return
		}
		exitCLI(commandActivity.OperationID)
		return
	}

	if len(chainedCmd.Commands) == 1 && !command.IsChainableCommand(chainedCmd.Commands[0].Type) {
		// Pour les commandes non chainables (ex: /prompt), passer le prompt à handleCommand
		if chainedCmd.Prompt != "" {
			chainedCmd.Commands[0].Raw = strings.TrimSpace(chainedCmd.Commands[0].Raw + " -- " + chainedCmd.Prompt)
		}
		handleCommand(chatSession, cfg, chainedCmd.Commands[0])
	} else if len(chainedCmd.Commands) > 1 || chainedCmd.Prompt != "" {
		handleCommandChain(chatSession, cfg, chainedCmd)
	} else if len(chainedCmd.Commands) == 1 {
		handleCommand(chatSession, cfg, chainedCmd.Commands[0])
	}
}

func exitCLI(operationID string) {
	ui.Warningln("\nExiting chat. Goodbye!")
	if dashboardActivity != nil {
		dashboardActivity.Publish(activity.Event{Category: "command", Status: "completed", Summary: "Command /exit completed", OperationID: operationID})
		dashboardActivity.Publish(activity.Event{Category: "session", Status: "info", Summary: "CLI session stopping"})
	}
	if chatSession != nil {
		chatSession.ShowSessionStats()
	}
	if cliShutdown != nil {
		cliShutdown()
	}
	os.Exit(0)
}

func handleCommandChain(chatSession *chat.Chat, cfg *config.Config, chainedCmd *command.ChainedCommand) {
	handleCommandChainWithRoleProcessor(chatSession, cfg, chainedCmd, chat.ProcessInputWithContext)
}

func handleCommandChainWithProcessor(chatSession *chat.Chat, cfg *config.Config, chainedCmd *command.ChainedCommand, process func(*chat.Chat, string, *config.Config)) {
	handleCommandChainWithRoleProcessor(chatSession, cfg, chainedCmd, func(session *chat.Chat, contextContent, prompt string, configured *config.Config) {
		input := contextContent
		if prompt != "" {
			if input != "" {
				input += "\n\n"
			}
			input += prompt
		}
		process(session, input, configured)
	})
}

func handleCommandChainWithRoleProcessor(chatSession *chat.Chat, cfg *config.Config, chainedCmd *command.ChainedCommand, process func(*chat.Chat, string, string, *config.Config)) {
	chainCtx := chatcontext.New()

	for _, cmd := range chainedCmd.Commands {
		switch cmd.Type {
		case "/file":
			if err := trackActivityWithError("file", "File operation", func() error {
				return chat.HandleFileCommand(chatSession, cmd.Raw, cfg, chainCtx)
			}); err != nil {
				return
			}
		case "/url":
			trackActivity("url", "URL operation", func() { chat.HandleURLCommand(chatSession, cmd.Raw, cfg, chainCtx) })
		case "/search":
			trackActivity("search", "Search operation", func() { chat.HandleSearchCommand(chatSession, cmd.Raw, cfg, chainCtx) })
		default:
			ui.Errorln("Command '%s' is not supported in a command chain.", cmd.Type)
			return
		}
	}

	if chainCtx.IsEmpty() {
		if chainedCmd.Prompt != "" {
			// This case is for when the user just types "-- some prompt"
			process(chatSession, "", chainedCmd.Prompt, cfg)
		}
		return
	}

	// We have context. Now check for a prompt.
	contextContent := chainCtx.String()
	chatSession.AddPendingSources(chainCtx.Sources())
	if chainedCmd.Prompt != "" {
		chatSession.QueueImageAttachments(chainCtx.ImageAttachments())
		process(chatSession, contextContent, chainedCmd.Prompt, cfg)
	} else {
		// Context loaded, but no prompt. Add to session and notify user.
		chatSession.AddContextMessageWithImages(contextContent, chainCtx.ImageAttachments())
		ui.AIln("Context from the command chain has been added. You can now ask questions about it.")
	}
}

func handleCommand(chatSession *chat.Chat, cfg *config.Config, cmd *command.Command) {
	// if the input is empty, return
	if cmd.Raw == "" {
		return
	}

	switch {
	case cmd.Type == "/clear":
		if err := chatSession.Clear(cfg); err != nil {
			ui.Warningln("Could not clear the conversation: %v", err)
		}
	case cmd.Type == "/history":
		chat.PrintHistory(chatSession)
	case cmd.Type == "/sessions":
		withResizeRedrawSuspended(chatSession, func() {
			if err := chat.HandleSessionsCommand(chatSession, cmd.Args); err != nil {
				ui.Errorln("Session manager failed: %v", err)
			}
		})
	case cmd.Type == "/branch":
		chat.HandleBranchCommand(chatSession, cmd.Args)
	case cmd.Type == "/retry":
		withResizeRedrawSuspended(chatSession, func() { chat.HandleRetryCommand(chatSession, cmd.Args, cfg) })
	case cmd.Type == "/notes":
		chat.HandleNotesCommand(chatSession, cmd.Args)
	case cmd.Type == "/context":
		chat.HandleContextCommandArgs(chatSession, cmd.Args, cfg)
	case cmd.Type == "/sources":
		withResizeRedrawSuspended(chatSession, func() { chat.HandleSourcesCommandArgs(chatSession, cmd.Args, cfg) })
	case cmd.Type == "/image":
		withResizeRedrawSuspended(chatSession, func() {
			trackActivity("image", "Image generation", func() { chat.HandleImageCommand(chatSession, cmd.Args, cfg) })
		})
	case cmd.Type == "/coordinate":
		withResizeRedrawSuspended(chatSession, func() {
			chat.HandleCoordinateCommand(chatSession, cfg, cmd.Args)
		})
	case cmd.Type == "/issue":
		withResizeRedrawSuspended(chatSession, chat.HandleIssueCommand)
	case cmd.Type == "/search":
		withResizeRedrawSuspended(chatSession, func() {
			trackActivity("search", "Search operation", func() { chat.HandleSearchCommand(chatSession, cmd.Raw, cfg, nil) })
		})
	case cmd.Type == "/file":
		_ = trackActivityWithError("file", "File operation", func() error {
			return chat.HandleFileCommand(chatSession, cmd.Raw, cfg, nil)
		})
	case cmd.Type == "/library":
		withResizeRedrawSuspended(chatSession, func() {
			trackActivity("library", "Library operation", func() { chat.HandleLibraryCommand(chatSession, cmd.Raw, cfg) })
		})
	case cmd.Type == "/url":
		trackActivity("url", "URL operation", func() { chat.HandleURLCommand(chatSession, cmd.Raw, cfg, nil) })
	case cmd.Type == "/export":
		chat.HandleExportCommand(chatSession, cfg)
	case cmd.Type == "/copy":
		withResizeRedrawSuspended(chatSession, func() {
			chat.HandleCopyCommand(chatSession)
		})
	case cmd.Type == "/config":
		previousTrayConfig := cfg.Tray
		previousSpeakConfig := cfg.Speak
		resetApplied := false
		withResizeRedrawSuspended(chatSession, func() {
			resetApplied = config.HandleConfiguration(cfg, chatSession)
		})
		if resetApplied {
			if api.IsRunning() {
				api.StopServer()
				ui.AIln("API server stopped after the configuration reset.")
			}
			if dashboardServer != nil {
				if running, _ := dashboardServer.Status(); running {
					handleDashboardCommand("off")
				}
			}
			if chatSession.Display != nil {
				chatSession.Display.SetHeader("DuckDuckGo AI Chat CLI · " + models.DisplayName(chatSession.Model))
				chatSession.Display.SetFramed(cfg.Appearance.FrameResponses)
			}
		}
		refreshDashboardSettings(cfg)
		if traySettingsChanged(previousTrayConfig, previousSpeakConfig, *cfg) {
			if response, err := tray.Send(context.Background(), tray.ActionReloadConfig); err != nil || response.Error != "" {
				if err != nil {
					ui.Warningln("Settings were saved, but the tray service could not fully apply them: %v", err)
				} else {
					ui.Warningln("Settings were saved, but the tray service could not fully apply them: %s", response.Error)
				}
			}
		}
	case cmd.Type == "/model":
		var newModel models.ModelAlias
		withResizeRedrawSuspended(chatSession, func() {
			newModel = models.HandleModelChange(chatSession, cmd.Args)
		})
		if newModel != "" {
			chatSession.ChangeModel(models.GetModel(string(newModel)))
			if dashboardActivity != nil {
				dashboardActivity.Publish(activity.Event{Category: "model", Status: "changed", Summary: "Active model changed", Model: string(chatSession.Model)})
			}
			cfg.DefaultModel = string(newModel)
			if err := config.SaveConfig(cfg); err != nil {
				ui.Errorln("Failed to save config: %v", err)
			}
		}
	case cmd.Type == "/help":
		chat.PrintWelcomeMessage()
	case cmd.Type == "/api":
		withResizeRedrawSuspended(chatSession, func() {
			if api.IsRunning() {
				confirm := false
				prompt := &survey.Confirm{
					Message: "The API server is currently running. Do you want to stop it?",
					Default: true,
				}
				if err := survey.AskOne(prompt, &confirm); err != nil {
					ui.Warningln("API stop canceled.")
					return
				}
				if confirm {
					api.StopServer()
				}
			} else {
				if !cfg.API.Enabled {
					ui.Warningln("API is disabled in the configuration. Use /config to enable it.")
					return
				}
				port := cfg.API.Port
				if cmd.Args != "" {
					if p, err := strconv.Atoi(cmd.Args); err == nil {
						port = p
					} else {
						ui.Errorln("Invalid port number.")
						return
					}
				}
				api.StartServer(chatSession, cfg, port)
			}
		})
	case cmd.Type == "/version":
		ui.AIln("DuckDuckGo AI Chat CLI version %s", Version)
		ui.Mutedln("Go version: %s", runtime.Version())
		ui.Mutedln("OS/Arch: %s/%s", runtime.GOOS, runtime.GOARCH)
		if _, err := update.CheckForUpdates(Version); err != nil {
			ui.Warningln("Could not check for updates: %v", err)
		}
	case cmd.Type == "/speak":
		runSpeakCommand()
	case cmd.Type == "/stats":
		// Show current session analytics
		if chatSession != nil {
			chatSession.ShowLiveSessionStats()
		} else {
			ui.Errorln("No active chat session found.")
		}
	case cmd.Type == "/dashboard":
		withResizeRedrawSuspended(chatSession, func() {
			handleDashboardCommand(cmd.Args)
		})
	case cmd.Type == "/update":
		// Handle update command
		force := strings.Contains(cmd.Args, "--force")
		if err := update.HandleUpdateCommand(Version, force); err != nil {
			ui.Errorln("Update failed: %v", err)
		}
	case cmd.Type == "/load":
		chat.HandleLoadCommand(chatSession, cmd.Args)
	case cmd.Type == "/prompt":
		withResizeRedrawSuspended(chatSession, func() {
			chat.HandlePromptCommand(chatSession, cmd.Raw, cfg)
		})
	default:
		// Check if the input is potentially pasted content (long text, URLs, etc.)
		if cfg.ConfirmLongInput && shouldConfirmLongInput(cmd.Raw) {
			confirmed := confirmSendMessage(cmd.Raw)
			if !confirmed {
				ui.Warningln("Message not sent.")
				return
			}
		}
		chat.ProcessInput(chatSession, cmd.Raw, cfg)
	}
}

func withResizeRedrawSuspended(chatSession *chat.Chat, run func()) {
	if chatSession == nil || chatSession.Display == nil {
		run()
		return
	}
	resume := chatSession.Display.SuspendRedraw()
	defer resume()
	run()
}

func trackActivity(category, summary string, run func()) {
	if dashboardActivity == nil {
		run()
		return
	}
	started := dashboardActivity.Publish(activity.Event{Category: category, Status: "started", Summary: summary + " started"})
	defer dashboardActivity.Publish(activity.Event{Category: category, Status: "completed", Summary: summary + " completed", OperationID: started.OperationID})
	run()
}

func trackActivityWithError(category, summary string, run func() error) error {
	if dashboardActivity == nil {
		return run()
	}
	started := dashboardActivity.Publish(activity.Event{Category: category, Status: "started", Summary: summary + " started"})
	if err := run(); err != nil {
		dashboardActivity.Publish(activity.Event{Category: category, Status: "failed", Summary: summary + " failed", OperationID: started.OperationID})
		return err
	}
	dashboardActivity.Publish(activity.Event{Category: category, Status: "completed", Summary: summary + " completed", OperationID: started.OperationID})
	return nil
}

// shouldConfirmLongInput determines if input should be confirmed before sending
func shouldConfirmLongInput(input string) bool {
	// Trim whitespace for accurate length calculation
	trimmedInput := strings.TrimSpace(input)

	// Check if input is longer than 500 characters
	if len(trimmedInput) > 500 {
		return true
	}

	// Check if input looks like a URL (starts with http/https or contains common URL patterns)
	if strings.HasPrefix(trimmedInput, "http://") || strings.HasPrefix(trimmedInput, "https://") {
		return true
	}

	// Check for other URL-like patterns (www. or contains multiple dots suggesting a domain)
	if strings.HasPrefix(trimmedInput, "www.") || (strings.Count(trimmedInput, ".") >= 2 && !strings.Contains(trimmedInput, " ")) {
		return true
	}

	// Check if input contains newlines (multiline paste)
	if strings.Count(trimmedInput, "\n") > 3 {
		return true
	}

	return false
}

// confirmSendMessage asks user to confirm sending the message
func confirmSendMessage(input string) bool {
	// Show preview of the input
	preview := input
	if len(preview) > 200 {
		preview = preview[:200] + "..."
	}

	ui.Warningln("\nDetected potentially long or pasted content:")
	ui.Mutedln("Preview: %s", strings.ReplaceAll(preview, "\n", "\\n"))

	confirm := false
	prompt := &survey.Confirm{
		Message: "Do you want to send this as a message to the AI?",
		Default: false,
	}

	err := survey.AskOne(prompt, &confirm, survey.WithStdio(os.Stdin, os.Stdout, os.Stderr))
	if err != nil {
		// If there's an error (like Ctrl+C), assume no
		return false
	}

	return confirm
}
