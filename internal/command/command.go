package command

import (
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// CommandRegistry holds all CLI commands with their metadata
type CommandRegistry struct {
	Commands map[string]CommandInfo
}

// CommandInfo holds metadata about a command
type CommandInfo struct {
	Name         string
	Description  string
	Usage        string
	Examples     []string
	IsChainable  bool
	RequiresArgs bool
	Category     string
}

// GetCommandRegistry returns the centralized command registry
func GetCommandRegistry() *CommandRegistry {
	registry := &CommandRegistry{
		Commands: map[string]CommandInfo{
			"/help": {
				Name:        "/help",
				Description: "Show the welcome message and command list",
				Usage:       "/help",
				Category:    "core",
			},
			"/exit": {
				Name:        "/exit",
				Description: "Exit the chat",
				Usage:       "/exit",
				Category:    "core",
			},
			"/speak": {
				Name:        "/speak",
				Description: "Start a live Duck.ai voice conversation",
				Usage:       "/speak [audio-file]",
				Category:    "core",
			},
			"/dictate": {
				Name:        "/dictate",
				Description: "Transcribe microphone speech or a saved audio file",
				Usage:       "/dictate [audio-file]",
				Category:    "core",
			},
			"/image": {
				Name:        "/image",
				Description: "Generate an image; omit idea for guided options",
				Usage:       "/image [idea]",
				Category:    "productivity",
			},
			"/coordinate": {
				Name:        "/coordinate",
				Description: "Coordinate Duck.ai models, then list or inspect saved coordinate reports",
				Usage:       "/coordinate [cancel|runs|show <run_id>]",
				Category:    "productivity",
			},
			"/issue": {
				Name:        "/issue",
				Description: "Open a prefilled GitHub issue form",
				Usage:       "/issue",
				Category:    "settings",
			},
			"/clear": {
				Name:        "/clear",
				Description: "Start a fresh chat and Duck.ai session",
				Usage:       "/clear",
				Category:    "core",
			},
			"/history": {
				Name:        "/history",
				Description: "Show the chat history",
				Usage:       "/history",
				Category:    "core",
			},
			"/sessions": {
				Name:        "/sessions",
				Description: "Find, organize, restore, or delete saved sessions",
				Usage:       "/sessions [query]",
				Category:    "core",
			},
			"/branch": {
				Name: "/branch", Description: "Create a reversible branch of the active conversation",
				Usage: "/branch [name]", Category: "core",
			},
			"/retry": {
				Name: "/retry", Description: "Regenerate the last chat answer, optionally with a new instruction",
				Usage: "/retry [instruction]", Category: "core",
			},
			"/notes": {
				Name: "/notes", Description: "Manage local notes attached to this session",
				Usage: "/notes [show|add <text>|clear]", Category: "core",
			},
			"/context": {
				Name:        "/context",
				Description: "Inspect context size, pin items, or compact the conversation",
				Usage:       "/context [pin|unpin|pins|compact]",
				Category:    "context",
			},
			"/sources": {
				Name:        "/sources",
				Description: "List, compare, audit, and save source sets",
				Usage:       "/sources [compare|audit|save|load|list|delete]",
				Category:    "context",
			},
			"/search": {
				Name:         "/search",
				Description:  "Search with a query",
				Usage:        "/search <query> [-- prompt]",
				IsChainable:  true,
				RequiresArgs: true,
				Category:     "context",
			},
			"/file": {
				Name:         "/file",
				Description:  "Chat with a file",
				Usage:        "/file <path> [-- prompt]",
				IsChainable:  true,
				RequiresArgs: false, // Can be used without args for file browser
				Category:     "context",
			},
			"/library": {
				Name:         "/library",
				Description:  "Chat with your library",
				Usage:        "/library [command] [args] [-- prompt]",
				IsChainable:  false,
				RequiresArgs: false,
				Category:     "context",
			},
			"/url": {
				Name:         "/url",
				Description:  "Chat with a URL",
				Usage:        "/url <url> [-- prompt]",
				IsChainable:  true,
				RequiresArgs: true,
				Category:     "context",
			},
			"/export": {
				Name:        "/export",
				Description: "Export the chat history",
				Usage:       "/export",
				Category:    "productivity",
			},
			"/copy": {
				Name:        "/copy",
				Description: "Copy the last response to the clipboard",
				Usage:       "/copy",
				Category:    "productivity",
			},
			"/config": {
				Name:        "/config",
				Description: "Open the configuration menu",
				Usage:       "/config",
				Category:    "settings",
			},
			"/model": {
				Name:        "/model",
				Description: "Change the chat model",
				Usage:       "/model [model_name]",
				Category:    "core",
			},
			"/version": {
				Name:        "/version",
				Description: "Show version information",
				Usage:       "/version",
				Category:    "settings",
			},
			"/api": {
				Name:        "/api",
				Description: "Start or stop the API server interactively",
				Usage:       "/api [port]",
				Category:    "settings",
			},
			"/stats": {
				Name:        "/stats",
				Description: "Show real-time session analytics",
				Usage:       "/stats",
				Category:    "settings",
			},
			"/dashboard": {
				Name:        "/dashboard",
				Description: "Open, start, stop, or check the local usage dashboard",
				Usage:       "/dashboard <on|off|open|status>",
				Category:    "settings",
			},
			"/update": {
				Name:        "/update",
				Description: "Update the CLI to the latest version",
				Usage:       "/update [--force]",
				Category:    "settings",
			},
			"/load": {
				Name:        "/load",
				Description: "Load a previous chat session, optionally with its full transcript",
				Usage:       "/load [session_id [--full]]",
				Category:    "core",
			},
			"/prompt": {
				Name:        "/prompt",
				Description: "Manage and load custom prompts",
				Usage:       "/prompt <load|add|edit|remove|list> [name] [-- prompt] OR /prompt",
				IsChainable: false,
				Category:    "context",
			},
		},
	}
	for name, examples := range map[string][]string{
		"/help": {"/help"}, "/exit": {"/exit"}, "/speak": {"/speak"}, "/image": {"/image", "/image a bird flying"}, "/issue": {"/issue"}, "/clear": {"/clear"}, "/history": {"/history"}, "/sessions": {"/sessions", "/sessions planning"},
		"/context": {"/context", "/context pin 2", "/context compact"}, "/sources": {"/sources", "/sources save references", "/sources compare source-1 source-2"},
		"/retry": {"/retry", "/retry explain with an example"}, "/branch": {"/branch", "/branch alternate-design"}, "/notes": {"/notes show", "/notes add investigate parser"},
		"/search":  {"/search Go concurrency", "/search Go concurrency -- Summarize the results"},
		"/file":    {"/file ./README.md", "/file ./main.go -- Explain this code"},
		"/library": {"/library", "/library add ./docs"},
		"/url":     {"/url https://example.com", "/url https://example.com -- Summarize this page"},
		"/export":  {"/export"}, "/copy": {"/copy"}, "/config": {"/config"},
		"/model": {"/model", "/model gpt-6-luna"}, "/version": {"/version"},
		"/api": {"/api", "/api 8080"}, "/stats": {"/stats"},
		"/dashboard": {"/dashboard on", "/dashboard open", "/dashboard off", "/dashboard status"},
		"/update":    {"/update", "/update --force"}, "/load": {"/load", "/load session_123", "/load session_123 --full"},
		"/prompt": {"/prompt", "/prompt list", "/prompt add concise -- Answer briefly"},
	} {
		info := registry.Commands[name]
		info.Examples = examples
		registry.Commands[name] = info
	}
	return registry
}

// GetSupportedCommands returns a list of all supported commands
func GetSupportedCommands() []string {
	registry := GetCommandRegistry()
	commands := make([]string, 0, len(registry.Commands))
	for cmdName := range registry.Commands {
		commands = append(commands, cmdName)
	}
	sort.Strings(commands)
	return commands
}

// GetCommandsByCategory returns commands grouped by category
func GetCommandsByCategory() map[string][]CommandInfo {
	registry := GetCommandRegistry()
	categories := make(map[string][]CommandInfo)

	for _, cmd := range registry.Commands {
		categories[cmd.Category] = append(categories[cmd.Category], cmd)
	}
	for category := range categories {
		sort.Slice(categories[category], func(i, j int) bool {
			return categories[category][i].Name < categories[category][j].Name
		})
	}

	return categories
}

// IsChainableCommand checks if a command can be used in a chain
func IsChainableCommand(cmdType string) bool {
	registry := GetCommandRegistry()
	if cmd, exists := registry.Commands[cmdType]; exists {
		return cmd.IsChainable
	}
	return false
}

// ExtractArguments extracts arguments from a command using regex patterns
func ExtractArguments(cmd *Command) map[string]string {
	args := make(map[string]string)

	switch cmd.Type {
	case "/search":
		// Extract search query
		if cmd.Args != "" {
			args["query"] = cmd.Args
		}

	case "/file":
		// Extract file path
		if cmd.Args != "" {
			args["path"] = cmd.Args
		}

	case "/url":
		// Extract URL
		if cmd.Args != "" {
			args["url"] = cmd.Args
		}

	case "/library":
		// Extract library subcommand and arguments
		parts := strings.Fields(cmd.Args)
		if len(parts) > 0 {
			args["subcommand"] = parts[0]
			if len(parts) > 1 {
				args["argument"] = strings.Join(parts[1:], " ")
			}
		}

	case "/model":
		// Extract model name/number
		if cmd.Args != "" {
			args["model"] = cmd.Args
		}

	case "/api":
		// Extract port number
		if cmd.Args != "" {
			args["port"] = cmd.Args
		}

	case "/export":
		// Extract export type
		if cmd.Args != "" {
			args["type"] = cmd.Args
		}

	case "/stats":
		// Stats command doesn't need arguments
		break
	}

	return args
}

// ValidateCommand performs additional validation on a parsed command
func ValidateCommand(cmd *Command) error {
	if _, exists := GetCommandRegistry().Commands[cmd.Type]; !exists {
		return fmt.Errorf("unknown command: %s", cmd.Type)
	}
	switch cmd.Type {
	case "/file":
		// An empty argument opens the interactive file picker.

	case "/url":
		if cmd.Args == "" {
			return fmt.Errorf("/url command requires a URL")
		}
		rawURL := strings.TrimSpace(cmd.Args)
		if !strings.Contains(rawURL, "://") {
			// WebContent accepts a bare host by adding HTTPS before navigation.
			rawURL = "https://" + rawURL
		}
		parsedURL, err := url.ParseRequestURI(rawURL)
		if err != nil || parsedURL.Hostname() == "" || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.User != nil {
			return fmt.Errorf("invalid URL format: %s", cmd.Args)
		}

	case "/search":
		if cmd.Args == "" {
			return fmt.Errorf("/search command requires a search query")
		}

	case "/model":
		// Model validation can be added here if needed

	case "/api":
		if cmd.Args != "" {
			port, err := strconv.Atoi(strings.TrimSpace(cmd.Args))
			if err != nil || port < 1 || port > 65535 {
				return fmt.Errorf("invalid API port %q: must be an integer from 1 to 65535", cmd.Args)
			}
		}

	case "/exit":
		if strings.TrimSpace(cmd.Args) != "" {
			return fmt.Errorf("/exit does not accept arguments")
		}

	case "/stats":
		// Stats command doesn't need validation
		break

	case "/dashboard":
		if cmd.Args != "" && cmd.Args != "on" && cmd.Args != "off" && cmd.Args != "open" && cmd.Args != "status" {
			return fmt.Errorf("invalid /dashboard usage: /dashboard on|off|open|status")
		}

	case "/update":
		// Update command doesn't need validation
		break
	}

	return nil
}

// ValidateChainedCommand rejects commands that cannot participate in context
// aggregation before the CLI performs any file, URL, or search operation.
func ValidateChainedCommand(chained *ChainedCommand) error {
	if chained == nil {
		return nil
	}
	if chained.Prompt != "" {
		for _, cmd := range chained.Commands {
			if cmd.Type == "/speak" || cmd.Type == "/dictate" {
				return fmt.Errorf("command %q cannot be used with -- prompt", cmd.Type)
			}
		}
	}
	if len(chained.Commands) < 2 {
		return nil
	}
	for _, cmd := range chained.Commands {
		if !IsChainableCommand(cmd.Type) {
			return fmt.Errorf("command %q cannot be used with &&", cmd.Type)
		}
	}
	return nil
}

// FormatCommand formats a command for display
func FormatCommand(cmd *Command) string {
	if cmd.Args != "" {
		return fmt.Sprintf("%s %s", cmd.Type, cmd.Args)
	}
	return cmd.Type
}

// FormatChainedCommand formats a chained command for display
func FormatChainedCommand(chainedCmd *ChainedCommand) string {
	var parts []string

	for _, cmd := range chainedCmd.Commands {
		parts = append(parts, FormatCommand(cmd))
	}

	result := strings.Join(parts, " && ")

	if chainedCmd.Prompt != "" {
		if result != "" {
			result += " -- " + chainedCmd.Prompt
		} else {
			result = chainedCmd.Prompt
		}
	}

	return result
}

// IsValidCommand checks if a command type is valid
func IsValidCommand(cmdType string) bool {
	registry := GetCommandRegistry()
	_, exists := registry.Commands[cmdType]
	return exists
}
