package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

const antiLeechList = "https://fastly.jsdelivr.net/gh/qianbinbin/transmission-block@blocklist/btn-all-ipv4.p2p"

type transferSettings struct {
	DHT        bool   `json:"dht"`
	AntiLeech  bool   `json:"antiLeech"`
	Encryption string `json:"encryption"`
	UTP        bool   `json:"utp"`
}

type engineTransfer struct {
	DHT          bool   `json:"dht-enabled"`
	Blocklist    bool   `json:"blocklist-enabled"`
	BlocklistURL string `json:"blocklist-url"`
	Rules        int    `json:"blocklist-size"`
	Encryption   string `json:"encryption"`
	UTP          bool   `json:"utp-enabled"`
}

type transferView struct {
	transferSettings
	Rules int `json:"rules"`
}

func (s engineTransfer) view() transferView {
	encryption := s.Encryption
	if encryption == "tolerated" {
		encryption = "allowed"
	}
	return transferView{transferSettings{s.DHT, s.Blocklist, encryption, s.UTP}, s.Rules}
}

func (a *app) engineTransfer(ctx context.Context) (engineTransfer, error) {
	var state engineTransfer
	fields := []string{"dht-enabled", "blocklist-enabled", "blocklist-url", "blocklist-size", "encryption", "utp-enabled"}
	err := a.rpc.call(ctx, "session-get", map[string]any{"fields": fields}, &state)
	return state, err
}

func (a *app) getTransferSettings(w http.ResponseWriter, r *http.Request) {
	a.transferMu.Lock()
	defer a.transferMu.Unlock()
	state, err := a.engineTransfer(r.Context())
	if err != nil {
		reportRPCError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, state.view())
}

func (a *app) saveTransferSettings(w http.ResponseWriter, r *http.Request) {
	data, ok := readBody(w, r, 2048)
	if !ok {
		return
	}
	var input struct {
		DHT        *bool  `json:"dht"`
		AntiLeech  *bool  `json:"antiLeech"`
		Encryption string `json:"encryption"`
		UTP        *bool  `json:"utp"`
	}
	if err := json.Unmarshal(data, &input); err != nil || input.DHT == nil || input.AntiLeech == nil ||
		input.UTP == nil || !validEncryption(input.Encryption) {
		apiError(w, http.StatusBadRequest, "传输设置不完整或加密模式无效")
		return
	}
	settings := transferSettings{*input.DHT, *input.AntiLeech, input.Encryption, *input.UTP}
	a.transferMu.Lock()
	defer a.transferMu.Unlock()

	state, err := a.engineTransfer(r.Context())
	if err != nil {
		reportRPCError(w, err)
		return
	}
	file := a.transferSettingsPath()
	encoded, err := json.Marshal(settings)
	if err != nil {
		reportTransferStorageError(w, err)
		return
	}
	staged, err := stageSettingsFile(file, encoded)
	if err != nil {
		reportTransferStorageError(w, err)
		return
	}
	defer os.Remove(staged)

	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 35*time.Second)
	defer cancel()
	if settings.AntiLeech && state.Rules == 0 {
		state.Rules, err = a.loadAntiLeechRules(ctx, state.BlocklistURL)
		if err != nil {
			log.Printf("Load peer blocklist: %v", err)
			apiError(w, http.StatusBadGateway, "无法获取反吸血规则，传输设置未保存")
			return
		}
	}
	if err := a.applyTransfer(ctx, state, settings); err != nil {
		a.rollbackTransfer(state)
		reportRPCError(w, err)
		return
	}
	if err := os.Rename(staged, file); err != nil {
		a.rollbackTransfer(state)
		reportTransferStorageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, transferView{settings, state.Rules})
}

func validEncryption(mode string) bool {
	return mode == "allowed" || mode == "preferred" || mode == "required"
}

func (a *app) applyTransfer(ctx context.Context, current engineTransfer, wanted transferSettings) error {
	if current.view().transferSettings == wanted {
		return nil
	}
	if current.view().Encryption != wanted.Encryption {
		value := wanted.Encryption
		if value == "allowed" {
			// Transmission 3 and 4.0 call the compatibility mode "tolerated".
			value = "tolerated"
		}
		err := a.rpc.call(ctx, "session-set", map[string]any{"encryption": value}, nil)
		var rejected rpcError
		if value == "tolerated" && errors.As(err, &rejected) {
			err = a.rpc.call(ctx, "session-set", map[string]any{"encryption": "allowed"}, nil)
		}
		if err != nil {
			return err
		}
	}
	return a.rpc.call(ctx, "session-set", map[string]any{
		"dht-enabled": wanted.DHT, "utp-enabled": wanted.UTP, "blocklist-enabled": wanted.AntiLeech,
	}, nil)
}

func (a *app) loadAntiLeechRules(ctx context.Context, source string) (int, error) {
	if source == "" || source == "http://www.example.com/BlocklistExample.gz" || source == "http://www.example.com/blocklist" {
		if err := a.rpc.call(ctx, "session-set", map[string]any{"blocklist-url": antiLeechList}, nil); err != nil {
			return 0, err
		}
	}
	var reply struct {
		Rules int `json:"blocklist-size"`
	}
	if err := a.rpc.call(ctx, "blocklist-update", nil, &reply); err != nil {
		return 0, err
	}
	if reply.Rules <= 0 {
		return 0, errors.New("blocklist contains no rules")
	}
	return reply.Rules, nil
}

func (a *app) rollbackTransfer(previous engineTransfer) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	state, err := a.engineTransfer(ctx)
	if err == nil {
		err = a.applyTransfer(ctx, state, previous.view().transferSettings)
	}
	if err != nil {
		log.Printf("Restore previous transfer settings: %v", err)
	}
}

func (a *app) transferSettingsPath() string {
	return filepath.Join(filepath.Dir(a.trackerFile), "transfer.json")
}

func reportTransferStorageError(w http.ResponseWriter, err error) {
	log.Printf("Save transfer settings: %v", err)
	apiError(w, http.StatusInternalServerError, "无法保存传输设置")
}

func (a *app) syncTransfer(ctx context.Context) error {
	if !a.transferMu.TryLock() {
		return nil
	}
	defer a.transferMu.Unlock()
	data, err := os.ReadFile(a.transferSettingsPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var wanted transferSettings
	if err := json.Unmarshal(data, &wanted); err != nil {
		return err
	}
	state, err := a.engineTransfer(ctx)
	if err != nil {
		return err
	}
	return a.applyTransfer(ctx, state, wanted)
}
