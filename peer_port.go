package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

type peerPortState struct {
	Port int    `json:"port"`
	Date string `json:"date"`
}

func (a *app) enginePeerPort(ctx context.Context) (int, error) {
	var state struct {
		Port int `json:"peer-port"`
	}
	err := a.rpc.call(ctx, "session-get", map[string]any{"fields": []string{"peer-port"}}, &state)
	if err == nil && (state.Port < 1 || state.Port > 65535) {
		err = errors.New("invalid BT port returned by Transmission")
	}
	return state.Port, err
}

func (a *app) getPeerPort(w http.ResponseWriter, r *http.Request) {
	port, err := a.enginePeerPort(r.Context())
	if err != nil {
		reportRPCError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"port": port})
}

func (a *app) rotatePeerPortDaily(ctx context.Context) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		if err := a.syncPeerPort(ctx, time.Now()); err != nil && ctx.Err() == nil {
			log.Printf("Sync BT peer port: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (a *app) syncPeerPort(ctx context.Context, now time.Time) error {
	current, err := a.enginePeerPort(ctx)
	if err != nil {
		return err
	}
	file := filepath.Join(filepath.Dir(a.trackerFile), "peer-port.json")
	today := now.In(a.portZone).Format(time.DateOnly)
	saved := peerPortState{Port: current, Date: today}
	data, err := os.ReadFile(file)
	switch {
	case err == nil:
		if err := json.Unmarshal(data, &saved); err != nil {
			return err
		}
		if saved.Port < 1 || saved.Port > 65535 {
			return errors.New("invalid persisted BT port")
		}
		if saved.Date == today {
			return a.applyPeerPort(ctx, current, saved.Port)
		}
		saved.Port, err = choosePeerPort(current, saved.Port)
		if err != nil {
			return err
		}
		saved.Date = today
	case errors.Is(err, os.ErrNotExist):
		// Keep the existing listen port until the next calendar day.
	default:
		return err
	}

	data, err = json.Marshal(saved)
	if err != nil {
		return err
	}
	staged, err := stageSettingsFile(file, data)
	if err != nil {
		return err
	}
	defer os.Remove(staged)
	// Persist the day's choice before switching so a restart repeats the same
	// change if it interrupts the RPC call.
	if err := os.Rename(staged, file); err != nil {
		return err
	}
	return a.applyPeerPort(ctx, current, saved.Port)
}

func (a *app) applyPeerPort(ctx context.Context, current, wanted int) error {
	if current == wanted {
		return nil
	}
	return a.rpc.call(ctx, "session-set", map[string]any{"peer-port": wanted, "peer-port-random-on-start": false}, nil)
}

func choosePeerPort(current, previous int) (int, error) {
	for range 32 {
		candidate := 49152 + rand.IntN(16384)
		if candidate == current || candidate == previous {
			continue
		}
		address := ":" + strconv.Itoa(candidate)
		tcp, err := net.Listen("tcp", address)
		if err != nil {
			continue
		}
		udp, err := net.ListenPacket("udp", address)
		tcp.Close()
		if err == nil {
			udp.Close()
			return candidate, nil
		}
	}
	return 0, errors.New("no available BT peer port found")
}
