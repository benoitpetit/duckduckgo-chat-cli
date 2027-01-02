//go:build !windows

package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"duckduckgo-chat-cli/internal/chat"
	"duckduckgo-chat-cli/internal/config"
	"duckduckgo-chat-cli/internal/models"
	"duckduckgo-chat-cli/internal/ui"

	"github.com/fatih/color"
)

const defaultWarmIdleDuration = 30 * time.Minute

func warmSocketPath() (string, error) {
	cacheDir, err := os.UserCacheDir()
	if err != nil || strings.TrimSpace(cacheDir) == "" {
		home, herr := os.UserHomeDir()
		if herr != nil {
			return "", fmt.Errorf("resolve cache dir: %w", herr)
		}
		cacheDir = filepath.Join(home, ".cache")
	}
	dir := filepath.Join(cacheDir, "duckduckgo-chat-cli")
	if info, err := os.Lstat(dir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("refusing symlinked cache dir %s", dir)
		}
		if !info.IsDir() {
			return "", fmt.Errorf("warm socket dir is not a directory: %s", dir)
		}
	} else if os.IsNotExist(err) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
	} else {
		return "", err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", err
	}
	return filepath.Join(dir, "warm.sock"), nil
}

func warmDaemonIdleTimeout() time.Duration {
	raw := strings.TrimSpace(os.Getenv("DUCKCHAT_WARM_IDLE_MINUTES"))
	if raw == "" {
		return defaultWarmIdleDuration
	}
	mins, err := strconv.Atoi(raw)
	if err != nil {
		return defaultWarmIdleDuration
	}
	if mins <= 0 {
		return 0
	}
	return time.Duration(mins) * time.Minute
}

func pingWarmSocket(sockPath string) bool {
	conn, err := net.DialTimeout("unix", sockPath, 250*time.Millisecond)
	if err != nil {
		return false
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(1 * time.Second))
	if _, err := conn.Write([]byte(`{"id":"ping","type":"ping"}` + "\n")); err != nil {
		return false
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return false
	}
	var ev stdioEvent
	return json.Unmarshal([]byte(line), &ev) == nil && ev.Type == "pong"
}

func runServeUnix() int {
	color.Output = io.Discard
	color.NoColor = true
	ui.SetSpinnerDisabled(true)

	cfg = config.Initialize()
	if !cfg.TOSAccepted {
		return 1
	}
	sockPath, err := warmSocketPath()
	if err != nil {
		fmt.Fprintln(os.Stderr, "duckchat warm daemon:", err)
		return 1
	}
	if info, err := os.Lstat(sockPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			fmt.Fprintln(os.Stderr, "duckchat warm daemon: refusing symlinked socket")
			return 1
		}
		if pingWarmSocket(sockPath) {
			return 0
		}
		_ = os.Remove(sockPath)
	}

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "duckchat warm daemon listen:", err)
		return 1
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		fmt.Fprintln(os.Stderr, "duckchat warm daemon chmod:", err)
		return 1
	}

	defaultModel := models.GetModel(cfg.DefaultModel)
	if defaultModel == "" {
		defaultModel = models.Default()
	}
	session := chat.NewChat("", "", "", "", defaultModel, cfg)
	runner := newStdioSessionRunner(session)

	shutdownCh := make(chan struct{})
	var shutdownOnce sync.Once
	requestShutdown := func() {
		shutdownOnce.Do(func() { close(shutdownCh) })
	}

	var idleMu sync.Mutex
	lastActivity := time.Now()
	touch := func() {
		idleMu.Lock()
		lastActivity = time.Now()
		idleMu.Unlock()
	}

	defer func() {
		runner.cancelActive()
		_ = ln.Close()
		_ = os.Remove(sockPath)
		_ = chat.ShutdownBrowser()
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		select {
		case <-sigCh:
			requestShutdown()
		case <-shutdownCh:
		}
		_ = ln.Close()
	}()

	if idleTimeout := warmDaemonIdleTimeout(); idleTimeout > 0 {
		go func() {
			ticker := time.NewTicker(time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-shutdownCh:
					return
				case <-ticker.C:
					idleMu.Lock()
					idleFor := time.Since(lastActivity)
					idleMu.Unlock()
					if !runner.isBusy() && idleFor >= idleTimeout {
						requestShutdown()
						_ = ln.Close()
						return
					}
				}
			}
		}()
	}

	chat.PrewarmBrowserAsync()

	var wg sync.WaitGroup
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				break
			}
			select {
			case <-shutdownCh:
				goto done
			default:
				continue
			}
		}
		touch()
		wg.Add(1)
		go func(c net.Conn) {
			defer wg.Done()
			defer c.Close()
			var outMu sync.Mutex
			enc := json.NewEncoder(c)
			enc.SetEscapeHTML(false)
			emit := func(ev stdioEvent) {
				outMu.Lock()
				_ = enc.Encode(ev)
				outMu.Unlock()
			}
			scanner := bufio.NewScanner(c)
			scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
			for scanner.Scan() {
				line := strings.TrimSpace(scanner.Text())
				if line == "" {
					continue
				}
				var req stdioRequest
				if err := json.Unmarshal([]byte(line), &req); err != nil {
					emit(stdioEvent{Type: "error", Error: "invalid json request"})
					continue
				}
				touch()
				action := strings.ToLower(strings.TrimSpace(req.Type))
				if action == "shutdown" {
					emit(stdioEvent{ID: req.ID, Type: "stopping"})
					requestShutdown()
					_ = ln.Close()
					return
				}
				if action == "exit" || action == "quit" {
					return
				}
				runner.handleRequest(req, emit)
				touch()
			}
		}(conn)
	}
done:
	wg.Wait()
	return 0
}

func stopWarmDaemon() error {
	sockPath, err := warmSocketPath()
	if err != nil {
		return err
	}
	conn, err := net.DialTimeout("unix", sockPath, 300*time.Millisecond)
	if err != nil {
		_ = os.Remove(sockPath)
		return nil
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	_, _ = conn.Write([]byte(`{"id":"stop","type":"shutdown"}` + "\n"))
	_, _ = bufio.NewReader(conn).ReadString('\n')
	return nil
}

func spawnWarmDaemonAsync() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return
	}
	defer devNull.Close()
	cmd := exec.Command(exe, "--serve-unix")
	cmd.Stdin = devNull
	cmd.Stdout = devNull
	cmd.Stderr = devNull
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return
	}
	_ = cmd.Process.Release()
}

func tryWarmOneShot(promptText string, model models.Model, reasoning string, onDelta func(string)) (string, bool, error) {
	sockPath, err := warmSocketPath()
	if err != nil {
		return "", false, nil
	}
	conn, err := net.DialTimeout("unix", sockPath, 250*time.Millisecond)
	if err != nil {
		return "", false, nil
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(90 * time.Second))

	reqID := fmt.Sprintf("os_%d", time.Now().UnixNano())
	req := stdioRequest{
		ID:        reqID,
		Type:      "ask",
		Prompt:    promptText,
		Model:     string(model),
		Reasoning: reasoning,
		Reset:     true,
	}
	encoded, err := json.Marshal(req)
	if err != nil {
		return "", false, err
	}
	if _, err := conn.Write(append(encoded, '\n')); err != nil {
		return "", false, nil
	}

	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev stdioEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		if ev.ID != reqID {
			continue
		}
		switch ev.Type {
		case "delta":
			if onDelta != nil && ev.Text != "" {
				onDelta(ev.Text)
			}
		case "done":
			return ev.Response, true, nil
		case "error":
			return "", true, errors.New(ev.Error)
		}
	}
	if err := scanner.Err(); err != nil {
		return "", true, err
	}
	return "", false, nil
}
