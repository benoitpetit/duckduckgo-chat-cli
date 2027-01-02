//go:build windows

package main

import (
	"fmt"
	"os"

	"duckduckgo-chat-cli/internal/models"
)

func runServeUnix() int {
	fmt.Fprintln(os.Stderr, "duckchat: --serve-unix is not supported on Windows")
	return 1
}

func stopWarmDaemon() error {
	return fmt.Errorf("--warm-stop is not supported on Windows")
}

func spawnWarmDaemonAsync() {}

func tryWarmOneShot(string, models.Model, string, func(string)) (string, bool, error) {
	return "", false, nil
}
