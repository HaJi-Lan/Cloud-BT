package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

func xVideoPost(target *url.URL) (uint64, int) {
	switch strings.ToLower(strings.TrimSuffix(target.Hostname(), ".")) {
	case "x.com", "www.x.com", "twitter.com", "www.twitter.com", "mobile.twitter.com":
	default:
		return 0, 0
	}
	path := strings.Trim(target.Path, "/")
	path = strings.TrimPrefix(path, "i/web/")
	parts := strings.Split(path, "/")
	if len(parts) >= 3 && parts[1] == "status" {
		parts = parts[1:]
	}
	if len(parts) < 2 || parts[0] != "status" {
		return 0, 0
	}
	id, err := strconv.ParseUint(parts[1], 10, 64)
	if err != nil {
		return 0, 0
	}
	index := 1
	if len(parts) == 4 && parts[2] == "video" {
		index, _ = strconv.Atoi(parts[3])
		if index < 1 || index > 16 {
			return 0, 0
		}
	}
	return id, index
}

type xVideoVariant struct {
	URL     string `json:"url"`
	Type    string `json:"content_type"`
	Bitrate int    `json:"bitrate"`
}

func xVideoLinks(ctx context.Context, client *http.Client, id uint64, index int) ([]videoCandidate, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	endpoint := url.URL{Scheme: "https", Host: "cdn.syndication.twimg.com", Path: "/tweet-result",
		RawQuery: url.Values{"id": {strconv.FormatUint(id, 10)}, "lang": {"en"}, "token": {xEmbedToken(id)}}.Encode()}
	response, err := requestVideoSource(ctx, client, &endpoint, "application/json", "")
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	var post struct {
		Kind  string `json:"__typename"`
		Media []struct {
			Video struct {
				Variants []xVideoVariant `json:"variants"`
			} `json:"video_info"`
		} `json:"mediaDetails"`
		Video struct {
			Variants []struct {
				Source string `json:"src"`
				Type   string `json:"type"`
			} `json:"variants"`
		} `json:"video"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, maxVideoPageSize)).Decode(&post); err != nil {
		if response.Body.(*videoResponseBody).readErr != nil {
			return nil, errVideoInterrupted
		}
		return nil, errors.New("无法读取 X 的公开帖子数据")
	}
	if post.Kind != "Tweet" {
		return nil, errors.New("X 的公开嵌入接口未公开这条帖子，请确认帖子可匿名访问")
	}

	var videos [][]xVideoVariant
	for _, item := range post.Media {
		if len(item.Video.Variants) > 0 {
			videos = append(videos, item.Video.Variants)
		}
	}
	if len(videos) == 0 && len(post.Video.Variants) > 0 {
		var variants []xVideoVariant
		for _, item := range post.Video.Variants {
			variants = append(variants, xVideoVariant{URL: item.Source, Type: item.Type})
		}
		videos = append(videos, variants)
	}
	if index > len(videos) {
		return nil, errors.New("X 的公开帖子数据中没有找到所选视频")
	}

	variants := videos[index-1]
	slices.SortStableFunc(variants, func(a, b xVideoVariant) int {
		switch {
		case a.Bitrate > b.Bitrate:
			return -1
		case a.Bitrate < b.Bitrate:
			return 1
		default:
			return 0
		}
	})
	var links []videoCandidate
	hasPlaylist := false
	for _, variant := range variants {
		target, err := parseVideoURL(variant.URL)
		if err != nil || !strings.EqualFold(target.Hostname(), "video.twimg.com") {
			continue
		}
		switch strings.ToLower(variant.Type) {
		case "video/mp4":
			links = append(links, videoCandidate{target, urlVideoQuality(target)})
		case "application/x-mpegurl", "application/vnd.apple.mpegurl":
			hasPlaylist = true
		}
		if len(links) == 16 {
			break
		}
	}
	if len(links) == 0 && hasPlaylist {
		return nil, errVideoPlaylist
	}
	if len(links) == 0 {
		return nil, errors.New("X 未返回可直接下载的 MP4 视频")
	}
	return links, nil
}

// Match the base-36 token used by X's public embed requests. Stop when the
// remaining fraction is within half an IEEE-754 step of the encoded value.
func xEmbedToken(id uint64) string {
	number := (float64(id) / 1e15) * math.Pi
	whole, fraction := math.Modf(number)
	tolerance := (math.Nextafter(number, math.Inf(1)) - number) / 2
	var digits uint64
	allMaxDigits := true
	for fraction >= tolerance {
		fraction *= 36
		tolerance *= 36
		digit := uint64(fraction)
		fraction -= float64(digit)
		digits = 36*digits + digit
		allMaxDigits = allMaxDigits && digit == 35
		if (fraction > 0.5 || (fraction == 0.5 && digit%2 == 1)) && fraction+tolerance > 1 {
			digits++
			if allMaxDigits {
				whole++
				digits = 0
			}
			break
		}
	}
	return strings.ReplaceAll(strconv.FormatUint(uint64(whole), 36)+strconv.FormatUint(digits, 36), "0", "")
}
