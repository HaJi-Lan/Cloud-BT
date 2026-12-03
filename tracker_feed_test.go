package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestTrackerSubscriptionsKeepLastSuccessfulAddresses(t *testing.T) {
	const manual = "udp://manual.example:80/announce"
	const fetched = "https://tracker.example/announce"
	var failed atomic.Bool
	var requests atomic.Int32
	feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if failed.Load() {
			http.Error(w, "offline", http.StatusBadGateway)
			return
		}
		fmt.Fprint(w, "# tracker list\r\n"+fetched+"\r\n"+fetched+"\r\n")
	}))
	defer feed.Close()

	var engineList atomic.Value
	engineList.Store(manual)
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Method string
			Args   map[string]any `json:"arguments"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		if request.Method == "session-set" {
			engineList.Store(request.Args["default-trackers"])
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"result":    "success",
			"arguments": map[string]any{"default-trackers": engineList.Load()},
		})
	}))
	defer engine.Close()

	ctx := context.Background()
	panel := &app{
		rpc:         newTransmission(engine.URL, "test"),
		trackerFile: filepath.Join(t.TempDir(), "trackers.txt"),
		feedClient:  feed.Client(),
	}
	if err := os.WriteFile(panel.trackerFile, []byte(manual), 0600); err != nil {
		t.Fatal(err)
	}
	config, err := panel.loadTrackerConfig(ctx)
	if err != nil || config.Manual != manual {
		t.Fatalf("legacy manual list: %q, %v", config.Manual, err)
	}
	config.Subscriptions = append(config.Subscriptions, trackerFeed{ID: "fixture", URL: feed.URL})
	if _, err := panel.storeTrackerConfig(ctx, config); err != nil {
		t.Fatal(err)
	}
	view, err := panel.updateTrackerFeeds(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(view.Subscriptions[0].Addresses, "\n"); got != fetched {
		t.Fatalf("fetched addresses: %q", got)
	}
	if got := engineList.Load(); got != manual+"\n\n"+fetched {
		t.Fatalf("effective tracker list: %q", got)
	}
	if _, err := panel.updateTrackerFeeds(ctx, false); err != nil || requests.Load() != 1 {
		t.Fatalf("fresh subscriptions should not be fetched: %d requests, %v", requests.Load(), err)
	}

	failed.Store(true)
	overdue := time.Now().Add(-25 * time.Hour)
	previous := view.Subscriptions[0].LastSuccess
	view.Subscriptions[0].LastAttempt = &overdue
	if _, err := panel.storeTrackerConfig(ctx, view.trackerConfig); err != nil {
		t.Fatal(err)
	}
	view, err = panel.updateTrackerFeeds(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	status := view.Subscriptions[0]
	if requests.Load() != 2 || status.Error == "" || status.LastSuccess == nil || previous == nil ||
		!status.LastSuccess.Equal(*previous) ||
		len(status.Addresses) != 1 || status.Addresses[0] != fetched {
		t.Fatalf("previous result not retained after the automatic retry: %#v", status)
	}
	engineList.Store("")
	if err := panel.syncTrackers(ctx); err != nil || engineList.Load() != manual+"\n\n"+fetched {
		t.Fatalf("restore effective tracker list: %q, %v", engineList.Load(), err)
	}
}
