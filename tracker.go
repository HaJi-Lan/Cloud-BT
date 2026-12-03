package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

const maxTrackerList = 64 << 10

func normalizeTrackers(text string) (string, error) {
	var lines []string
	seen := make(map[string]bool)
	newTier := false
	for index, line := range strings.Split(text, "\n") {
		address := strings.TrimSpace(line)
		if address == "" {
			newTier = len(lines) > 0
			continue
		}
		parsed, err := url.ParseRequestURI(address)
		if err != nil || parsed.Hostname() == "" || parsed.User != nil || strings.Contains(address, "#") ||
			strings.IndexFunc(address, unicode.IsSpace) >= 0 {
			return "", fmt.Errorf("第 %d 行不是有效的 Tracker 地址", index+1)
		}
		switch parsed.Scheme {
		case "http", "https", "udp", "ws", "wss":
		default:
			return "", fmt.Errorf("第 %d 行的 Tracker 协议不受支持（可用 HTTP、HTTPS、UDP、WS、WSS）", index+1)
		}
		if seen[address] {
			continue
		}
		seen[address] = true
		if newTier {
			lines = append(lines, "")
			newTier = false
		}
		lines = append(lines, address)
	}
	return strings.Join(lines, "\n"), nil
}

type trackerSettings struct {
	Text *string `json:"default-trackers"`
}

func (a *app) engineTrackers(ctx context.Context) (trackerSettings, error) {
	var settings trackerSettings
	err := a.rpc.call(ctx, "session-get", map[string]any{"fields": []string{"default-trackers"}}, &settings)
	return settings, err
}

func (a *app) setEngineTrackers(ctx context.Context, text string) error {
	return a.rpc.call(ctx, "session-set", map[string]any{"default-trackers": text}, nil)
}

type trackerConfig struct {
	Manual        string        `json:"trackers"`
	Subscriptions []trackerFeed `json:"subscriptions"`
}

type trackerView struct {
	trackerConfig
	ApplyError string `json:"applyError,omitempty"`
}

func (a *app) trackerConfigPath() string {
	return filepath.Join(filepath.Dir(a.trackerFile), "trackers.json")
}

// loadTrackerConfig is called with trackerMu held. It also reads settings
// saved by the original manual-only editor.
func (a *app) loadTrackerConfig(ctx context.Context) (trackerConfig, error) {
	config := trackerConfig{Subscriptions: []trackerFeed{}}
	data, err := os.ReadFile(a.trackerConfigPath())
	if err == nil {
		err = json.Unmarshal(data, &config)
		return config, err
	}
	if !errors.Is(err, os.ErrNotExist) {
		return config, err
	}
	data, err = os.ReadFile(a.trackerFile)
	if err == nil {
		config.Manual = string(data)
		return config, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return config, err
	}
	settings, err := a.engineTrackers(ctx)
	if settings.Text != nil {
		config.Manual = *settings.Text
	}
	return config, err
}

func (config trackerConfig) combined() (string, error) {
	parts := []string{config.Manual}
	for _, feed := range config.Subscriptions {
		parts = append(parts, strings.Join(feed.Addresses, "\n\n"))
	}
	return normalizeTrackers(strings.Join(parts, "\n\n"))
}

func (a *app) listTrackers(w http.ResponseWriter, r *http.Request) {
	a.trackerMu.Lock()
	defer a.trackerMu.Unlock()
	config, err := a.loadTrackerConfig(r.Context())
	if err != nil {
		reportRPCError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, trackerView{trackerConfig: config})
}

func (a *app) saveTrackers(w http.ResponseWriter, r *http.Request) {
	data, ok := readBody(w, r, maxTrackerList)
	if !ok {
		return
	}
	text, err := normalizeTrackers(string(data))
	if err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}

	a.trackerMu.Lock()
	defer a.trackerMu.Unlock()
	config, err := a.loadTrackerConfig(r.Context())
	if err != nil {
		reportRPCError(w, err)
		return
	}
	config.Manual = text
	a.commitTrackerConfig(w, r.Context(), config)
}

func (a *app) commitTrackerConfig(w http.ResponseWriter, ctx context.Context, config trackerConfig) {
	view, err := a.storeTrackerConfig(ctx, config)
	if err != nil {
		reportTrackerStorageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (a *app) storeTrackerConfig(ctx context.Context, config trackerConfig) (trackerView, error) {
	view := trackerView{trackerConfig: config}
	text, err := config.combined()
	if err != nil {
		return view, err
	}
	data, err := json.Marshal(config)
	if err != nil {
		return view, err
	}
	staged, err := stageSettingsFile(a.trackerConfigPath(), data)
	if err != nil {
		return view, err
	}
	defer os.Remove(staged)
	if err := os.Rename(staged, a.trackerConfigPath()); err != nil {
		return view, err
	}
	if err := a.applyTrackerConfig(ctx, text); err != nil {
		view.ApplyError = "已保存，下载引擎暂不可用，稍后会自动重试"
		if errors.Is(err, errUnsupportedTrackers) {
			view.ApplyError = errUnsupportedTrackers.Error()
		}
	}
	return view, nil
}

func stageSettingsFile(name string, data []byte) (string, error) {
	dir := filepath.Dir(name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	file, err := os.CreateTemp(dir, ".settings-*")
	if err != nil {
		return "", err
	}
	_, writeErr := file.Write(data)
	err = errors.Join(writeErr, file.Sync(), file.Close())
	if err != nil {
		os.Remove(file.Name())
		return "", err
	}
	return file.Name(), nil
}

func reportTrackerStorageError(w http.ResponseWriter, err error) {
	log.Printf("Save Tracker settings: %v", err)
	apiError(w, http.StatusInternalServerError, "无法保存全局 Tracker 设置")
}

func (a *app) restoreSettings(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		if err := a.syncTrackers(ctx); err != nil && ctx.Err() == nil {
			log.Printf("Sync Tracker settings: %v", err)
		}
		if err := a.syncTransfer(ctx); err != nil && ctx.Err() == nil {
			log.Printf("Sync transfer settings: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (a *app) syncTrackers(ctx context.Context) error {
	a.trackerMu.Lock()
	defer a.trackerMu.Unlock()
	if _, err := os.Stat(a.trackerConfigPath()); errors.Is(err, os.ErrNotExist) {
		if _, err := os.Stat(a.trackerFile); errors.Is(err, os.ErrNotExist) {
			return nil
		}
	}
	config, err := a.loadTrackerConfig(ctx)
	if err != nil {
		return err
	}
	text, err := config.combined()
	if err != nil {
		return err
	}
	err = a.applyTrackerConfig(ctx, text)
	if errors.Is(err, errUnsupportedTrackers) {
		return nil
	}
	return err
}

var errUnsupportedTrackers = errors.New("应用全局 Tracker 需要 Transmission 4.0 或更新版本")

func (a *app) applyTrackerConfig(ctx context.Context, text string) error {
	settings, err := a.engineTrackers(ctx)
	if err != nil {
		return err
	}
	if settings.Text == nil {
		return errUnsupportedTrackers
	}
	if *settings.Text == text {
		return nil
	}
	return a.setEngineTrackers(ctx, text)
}
