package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strings"
	"time"
	"unicode"

	"golang.org/x/net/html"
)

const maxVideoPageSize = 2 << 20

func parseVideoURL(text string) (*url.URL, error) {
	target, err := url.Parse(text)
	if err != nil || target.Hostname() == "" || target.User != nil ||
		(target.Scheme != "http" && target.Scheme != "https") {
		return nil, errors.New("请输入公开的 HTTP 或 HTTPS 视频或网页地址")
	}
	if port := target.Port(); port != "" && port != "80" && port != "443" {
		return nil, errors.New("视频网址仅支持 HTTP/HTTPS 标准端口")
	}
	host := target.Hostname()
	ip, ipErr := netip.ParseAddr(host)
	if (ipErr == nil && (ip.Zone() != "" || !publicFeedAddress(ip))) ||
		strings.EqualFold(strings.TrimSuffix(host, "."), "localhost") {
		return nil, errors.New("视频来源必须能通过公网访问")
	}
	target.Fragment = ""
	return target, nil
}

func newSiteVideoClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: dialPublicSource, TLSHandshakeTimeout: 8 * time.Second,
			ResponseHeaderTimeout: 12 * time.Second, IdleConnTimeout: 30 * time.Second,
			MaxResponseHeaderBytes: 64 << 10, ForceAttemptHTTP2: true,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 6 {
				return errors.New("视频网址重定向次数过多")
			}
			req.Header.Del("Referer")
			_, err := parseVideoURL(req.URL.String())
			return err
		},
	}
}

type resolvedVideo struct {
	response *http.Response
	reader   *bufio.Reader
	name     string
	ext      string
}

func requestVideoSource(ctx context.Context, client *http.Client, target *url.URL) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, errors.New("无法读取视频网址")
	}
	req.Header.Set("User-Agent", "Cloud-BT/1.0")
	req.Header.Set("Accept", "video/*,text/html;q=0.9,*/*;q=0.5")
	response, err := client.Do(req)
	if err != nil {
		return nil, errors.New("无法访问视频来源，请检查网址和服务器网络")
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		return nil, errors.New("来源网站拒绝请求或资源已失效")
	}
	return response, nil
}

func resolveSiteVideo(ctx context.Context, client *http.Client, target *url.URL) (*resolvedVideo, error) {
	response, err := requestVideoSource(ctx, client, target)
	if err != nil {
		return nil, err
	}
	reader := bufio.NewReader(response.Body)
	if video := identifySiteVideo(response, reader); video != nil {
		return video, nil
	}
	sample, _ := reader.Peek(512)
	mediaType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if mediaType != "text/html" && mediaType != "application/xhtml+xml" && !strings.HasPrefix(http.DetectContentType(sample), "text/html") {
		response.Body.Close()
		return nil, errors.New("此地址未返回受支持的视频文件，请使用视频直链或可公开访问的播放页")
	}
	links := pageVideoLinks(io.LimitReader(reader, maxVideoPageSize), response.Request.URL)
	response.Body.Close()
	for _, link := range links {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		response, err := requestVideoSource(ctx, client, link)
		if err != nil {
			continue
		}
		reader := bufio.NewReader(response.Body)
		if video := identifySiteVideo(response, reader); video != nil {
			return video, nil
		}
		response.Body.Close()
	}
	return nil, errors.New("未找到可下载的视频文件。请尝试 MP4、WebM、MKV、MOV 等公开直链")
}

func pageVideoLinks(reader io.Reader, page *url.URL) []*url.URL {
	tokenizer := html.NewTokenizer(reader)
	var candidates []string
	inVideo := false
	base := page
	hasBase := false
	for len(candidates) < 16 {
		kind := tokenizer.Next()
		if kind == html.ErrorToken {
			break
		}
		if kind == html.EndTagToken {
			tag, _ := tokenizer.TagName()
			if string(tag) == "video" {
				inVideo = false
			}
			continue
		}
		if kind != html.StartTagToken && kind != html.SelfClosingTagToken {
			continue
		}
		tag := tokenizer.Token()
		switch tag.Data {
		case "video":
			inVideo = kind == html.StartTagToken
			candidates = append(candidates, htmlAttr(tag, "src"))
		case "source":
			if inVideo {
				candidates = append(candidates, htmlAttr(tag, "src"))
			}
		case "meta":
			key := htmlAttr(tag, "property")
			if key == "" {
				key = htmlAttr(tag, "name")
			}
			switch strings.ToLower(key) {
			case "og:video", "og:video:url", "og:video:secure_url", "twitter:player:stream":
				candidates = append(candidates, htmlAttr(tag, "content"))
			}
		case "base":
			if !hasBase {
				if href := htmlAttr(tag, "href"); href != "" {
					hasBase = true
					if parsed, err := page.Parse(href); err == nil {
						if allowed, err := parseVideoURL(parsed.String()); err == nil {
							base = allowed
						}
					}
				}
			}
		}
		if len(candidates) > 0 && candidates[len(candidates)-1] == "" {
			candidates = candidates[:len(candidates)-1]
		}
	}
	seen := map[string]bool{page.String(): true}
	var links []*url.URL
	for _, candidate := range candidates {
		if len(candidate) > 4096 {
			continue
		}
		resolved, err := base.Parse(candidate)
		if err != nil {
			continue
		}
		link, err := parseVideoURL(resolved.String())
		if err == nil && !seen[link.String()] {
			links = append(links, link)
			seen[link.String()] = true
		}
	}
	return links
}

func htmlAttr(tag html.Token, key string) string {
	for _, attr := range tag.Attr {
		if attr.Key == key {
			return strings.TrimSpace(attr.Val)
		}
	}
	return ""
}

func identifySiteVideo(response *http.Response, reader *bufio.Reader) *resolvedVideo {
	sample, _ := reader.Peek(512)
	_, disposition, _ := mime.ParseMediaType(response.Header.Get("Content-Disposition"))
	name := disposition["filename"]
	if name == "" {
		name = strings.TrimSuffix(response.Request.URL.Path, "/")
	}
	name = strings.ReplaceAll(name, "\\", "/")
	name = path.Base(name)
	ext := strings.ToLower(path.Ext(name))
	switch {
	case len(sample) >= 12 && string(sample[4:8]) == "ftyp":
		switch string(sample[8:12]) {
		case "qt  ":
			ext = ".mov"
		case "3gp4", "3gp5", "3gp6", "3g2a":
			ext = ".3gp"
		case "avif", "avis", "heic", "heix", "mif1", "msf1", "M4A ", "M4B ":
			return nil
		default:
			ext = ".mp4"
		}
	case bytes.HasPrefix(sample, []byte{0x1a, 0x45, 0xdf, 0xa3}):
		if bytes.Contains(sample[:min(len(sample), 128)], []byte("webm")) {
			ext = ".webm"
		} else {
			ext = ".mkv"
		}
	case len(sample) >= 12 && string(sample[:4]) == "RIFF" && string(sample[8:12]) == "AVI ":
		ext = ".avi"
	case bytes.HasPrefix(sample, []byte("FLV")) && len(sample) >= 9 && sample[3] == 1 && sample[4]&1 != 0:
		ext = ".flv"
	case bytes.HasPrefix(sample, []byte("OggS")) && bytes.Contains(sample, []byte("theora")):
		ext = ".ogv"
	default:
		return nil
	}
	stem := strings.TrimSuffix(name, path.Ext(name))
	stem = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf) || strings.ContainsRune(`<>:"/\|?*`, r) {
			return -1
		}
		return r
	}, stem)
	stem = strings.Trim(stem, " .")
	if stem == "" {
		stem = "video"
	}
	runes := []rune(stem)
	return &resolvedVideo{response: response, reader: reader, name: string(runes[:min(len(runes), 96)]) + ext, ext: ext}
}
