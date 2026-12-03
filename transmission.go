package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

const sessionHeader = "X-Transmission-Session-Id"

type transmission struct {
	url      string
	password string
	client   *http.Client
	mutex    sync.RWMutex
	session  string
}

func newTransmission(url, password string) *transmission {
	return &transmission{url: url, password: password, client: &http.Client{
		Timeout: 12 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: &http.Transport{IdleConnTimeout: 30 * time.Second},
	}}
}

type rpcError string

func (e rpcError) Error() string { return string(e) }

func (t *transmission) call(ctx context.Context, method string, args map[string]any, out any) error {
	// Transmission 3 and 4 both accept this version of the RPC protocol.
	payload, err := json.Marshal(map[string]any{"method": method, "arguments": args})
	if err != nil {
		return err
	}
	t.mutex.RLock()
	session := t.session
	t.mutex.RUnlock()

	for range 3 {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.url, bytes.NewReader(payload))
		if err != nil {
			return err
		}
		req.SetBasicAuth("cloud-bt", t.password)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(sessionHeader, session)
		resp, err := t.client.Do(req)
		if err != nil {
			return err
		}
		if resp.StatusCode == http.StatusConflict {
			session = resp.Header.Get(sessionHeader)
			io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			if session == "" {
				break
			}
			t.mutex.Lock()
			t.session = session
			t.mutex.Unlock()
			continue
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			return fmt.Errorf("Transmission HTTP %d", resp.StatusCode)
		}
		var reply struct {
			Result string
			Args   json.RawMessage `json:"arguments"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&reply)
		resp.Body.Close()
		if err != nil {
			return err
		}
		if reply.Result == "" {
			return errors.New("Transmission returned no RPC result")
		}
		if reply.Result != "success" {
			return rpcError(reply.Result)
		}
		if out == nil {
			return nil
		}
		return json.Unmarshal(reply.Args, out)
	}
	return errors.New("Transmission RPC session negotiation failed")
}
