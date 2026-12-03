package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
)

const trackerFeedInterval = 24 * time.Hour

type trackerFeed struct {
	ID          string     `json:"id"`
	URL         string     `json:"url"`
	Addresses   []string   `json:"addresses"`
	LastAttempt *time.Time `json:"lastAttempt,omitempty"`
	LastSuccess *time.Time `json:"lastSuccess,omitempty"`
	Error       string     `json:"error,omitempty"`
}

func parseTrackerSource(text string) (*url.URL, error) {
	target, err := url.ParseRequestURI(text)
	if err != nil || target.Hostname() == "" || target.User != nil || strings.Contains(text, "#") ||
		(target.Scheme != "http" && target.Scheme != "https") {
		return nil, errors.New("请输入有效的 HTTP 或 HTTPS 订阅地址")
	}
	return target, nil
}

func newTrackerFeedClient() *http.Client {
	transport := &http.Transport{
		DialContext:           dialTrackerSource,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 6 * time.Second,
	}
	return &http.Client{
		Timeout:   9 * time.Second,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("订阅重定向次数过多")
			}
			req.Header.Del("Referer")
			_, err := parseTrackerSource(req.URL.String())
			return err
		},
	}
}

var restrictedFeedNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2002::/16"),
}

func publicFeedAddress(address netip.Addr) bool {
	address = address.Unmap()
	if !address.IsGlobalUnicast() || address.IsPrivate() {
		return false
	}
	for _, prefix := range restrictedFeedNetworks {
		if prefix.Contains(address) {
			return false
		}
	}
	return true
}

func dialTrackerSource(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	resolved, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	dialer := net.Dialer{Timeout: 3 * time.Second}
	var lastErr error
	for _, ip := range resolved {
		if publicFeedAddress(ip) {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, errors.New("订阅源必须能通过公网访问")
}

func (a *app) addTrackerFeed(w http.ResponseWriter, r *http.Request) {
	data, ok := readBody(w, r, 4096)
	if !ok {
		return
	}
	target, err := parseTrackerSource(strings.TrimSpace(string(data)))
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
	for _, feed := range config.Subscriptions {
		if feed.URL == target.String() {
			apiError(w, http.StatusConflict, "该订阅地址已存在")
			return
		}
	}
	if len(config.Subscriptions) >= 16 {
		apiError(w, http.StatusBadRequest, "最多可添加 16 个订阅源")
		return
	}
	config.Subscriptions = append(config.Subscriptions, trackerFeed{
		ID: rand.Text(), URL: target.String(), Addresses: []string{},
	})
	a.commitTrackerConfig(w, r.Context(), config)
}

func (a *app) removeTrackerFeed(w http.ResponseWriter, r *http.Request) {
	a.trackerMu.Lock()
	defer a.trackerMu.Unlock()
	config, err := a.loadTrackerConfig(r.Context())
	if err != nil {
		reportRPCError(w, err)
		return
	}
	for index, feed := range config.Subscriptions {
		if feed.ID == r.PathValue("id") {
			config.Subscriptions = append(config.Subscriptions[:index], config.Subscriptions[index+1:]...)
			a.commitTrackerConfig(w, r.Context(), config)
			return
		}
	}
	apiError(w, http.StatusNotFound, "订阅不存在")
}

func (a *app) refreshTrackerFeeds(w http.ResponseWriter, r *http.Request) {
	view, err := a.updateTrackerFeeds(r.Context(), true)
	if errors.Is(err, errFeedUpdateRunning) {
		apiError(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		log.Printf("Refresh Tracker feeds: %v", err)
		apiError(w, http.StatusInternalServerError, "无法更新 Tracker 订阅")
		return
	}
	writeJSON(w, http.StatusOK, view)
}

var errFeedUpdateRunning = errors.New("正在更新订阅，请稍后再试")

func (a *app) refreshTrackerFeedsDaily(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		if _, err := a.updateTrackerFeeds(ctx, false); err != nil &&
			!errors.Is(err, errFeedUpdateRunning) && ctx.Err() == nil {
			log.Printf("Automatic Tracker feed update: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (a *app) updateTrackerFeeds(ctx context.Context, force bool) (trackerView, error) {
	if !a.refreshMu.TryLock() {
		return trackerView{}, errFeedUpdateRunning
	}
	defer a.refreshMu.Unlock()

	a.trackerMu.Lock()
	config, err := a.loadTrackerConfig(ctx)
	a.trackerMu.Unlock()
	if err != nil {
		return trackerView{}, err
	}
	now := time.Now().UTC()
	var pending []trackerFeed
	for _, feed := range config.Subscriptions {
		if force || feed.LastAttempt == nil || !now.Before(feed.LastAttempt.Add(trackerFeedInterval)) {
			pending = append(pending, feed)
		}
	}
	if len(pending) == 0 {
		return trackerView{trackerConfig: config}, nil
	}
	var tasks sync.WaitGroup
	tasks.Add(len(pending))
	for index := range pending {
		go func() {
			defer tasks.Done()
			pending[index] = a.fetchTrackerFeed(ctx, pending[index])
		}()
	}
	tasks.Wait()
	if err := ctx.Err(); err != nil {
		return trackerView{}, err
	}

	ready := make(map[string]trackerFeed, len(pending))
	for _, feed := range pending {
		ready[feed.ID] = feed
	}
	a.trackerMu.Lock()
	defer a.trackerMu.Unlock()
	config, err = a.loadTrackerConfig(ctx)
	if err != nil {
		return trackerView{}, err
	}
	for index, feed := range config.Subscriptions {
		if updated, ok := ready[feed.ID]; ok {
			config.Subscriptions[index] = updated
		}
	}
	return a.storeTrackerConfig(ctx, config)
}

func (a *app) fetchTrackerFeed(ctx context.Context, feed trackerFeed) trackerFeed {
	addresses, err := trackerFeedAddresses(ctx, a.feedClient, feed.URL)
	now := time.Now().UTC()
	feed.LastAttempt = &now
	if err != nil {
		feed.Error = err.Error()
		return feed
	}
	feed.Error = ""
	feed.Addresses = addresses
	feed.LastSuccess = &now
	return feed
}

func trackerFeedAddresses(ctx context.Context, client *http.Client, source string) ([]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return nil, errors.New("订阅地址无效")
	}
	req.Header.Set("Accept", "text/plain")
	resp, err := client.Do(req)
	if err != nil {
		// Avoid echoing source URLs or transport details in the update history.
		return nil, errors.New("无法访问订阅源")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("订阅源返回 HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxTrackerList+1))
	if err != nil {
		return nil, errors.New("无法读取订阅内容")
	}
	if len(data) > maxTrackerList {
		return nil, errors.New("订阅内容超过 64 KiB")
	}
	text := strings.TrimPrefix(string(data), "\ufeff")
	var candidates []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			candidates = append(candidates, line)
		}
	}
	normalized, err := normalizeTrackers(strings.Join(candidates, "\n"))
	if err != nil || normalized == "" {
		return nil, errors.New("订阅需返回纯文本 Tracker 列表，每行一个地址")
	}
	return strings.Split(normalized, "\n"), nil
}
