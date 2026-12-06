package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"slices"
	"strings"
	"time"
	"unicode"

	"golang.org/x/net/html"
)

const maxVideoPageSize = 2 << 20
const videoSourceAccept = "video/*,text/html;q=0.9,*/*;q=0.5"

var (
	errNoPageVideo                = errors.New("未找到可下载的视频文件。请尝试 MP4、WebM、MKV、MOV 等公开直链")
	errVideoCandidatesUnavailable = errors.New("已找到视频地址，但来源未返回可下载的视频文件。地址可能已失效或需要登录")
	errVideoPlaylist              = errors.New("找到的资源是 M3U8 分段流，当前需要可直接下载的视频文件")
)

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
	width    int
	height   int
}

type videoCandidate struct {
	*url.URL
	quality int
}

type pageVideoCandidate struct {
	link    string
	quality int
}

func requestVideoSource(ctx context.Context, client *http.Client, target *url.URL, accept, referer string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, errors.New("无法读取视频网址")
	}
	req.Header.Set("User-Agent", "Cloud-BT/1.0")
	req.Header.Set("Accept", accept)
	req.Header.Set("Accept-Encoding", "identity")
	if referer != "" {
		req.Header.Set("Referer", referer)
	}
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

func strongVideoETag(response *http.Response) string {
	tag := response.Header.Get("ETag")
	if response.Uncompressed || !plainVideoEncoding(response) || len(tag) < 2 || tag[0] != '"' || tag[len(tag)-1] != '"' {
		return ""
	}
	return tag
}

func plainVideoEncoding(response *http.Response) bool {
	encoding := response.Header.Get("Content-Encoding")
	return encoding == "" || strings.EqualFold(encoding, "identity")
}

func resumeVideoSource(ctx context.Context, client *http.Client, full *http.Response, job siteVideoJob) *http.Response {
	if job.Bytes <= 0 || job.Bytes >= job.Total || job.Total != full.ContentLength ||
		job.MediaURL != full.Request.URL.String() || job.ETag == "" || job.ETag != strongVideoETag(full) {
		return nil
	}
	req := full.Request.Clone(ctx)
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-", job.Bytes))
	req.Header.Set("If-Range", job.ETag)
	response, err := client.Do(req)
	if err != nil {
		return nil
	}
	expectedRange := fmt.Sprintf("bytes %d-%d/%d", job.Bytes, job.Total-1, job.Total)
	if response.StatusCode == http.StatusPartialContent && response.Request.URL.String() == job.MediaURL &&
		response.Header.Get("Content-Range") == expectedRange &&
		(response.ContentLength == -1 || response.ContentLength == job.Total-job.Bytes) &&
		plainVideoEncoding(response) && (response.Header.Get("ETag") == "" || response.Header.Get("ETag") == job.ETag) {
		return response
	}
	response.Body.Close()
	return nil
}

func resolveSiteVideo(ctx context.Context, client *http.Client, target *url.URL) (*resolvedVideo, error) {
	if id, index := xVideoPost(target); id != 0 {
		links, err := xVideoLinks(ctx, client, id, index)
		if err != nil {
			return nil, err
		}
		return resolveVideoLinks(ctx, client, links, "https://x.com/")
	}
	response, err := requestVideoSource(ctx, client, target, videoSourceAccept, "")
	if err != nil {
		return nil, err
	}
	reader := bufio.NewReader(response.Body)
	if video := identifySiteVideo(response, reader); video != nil {
		video.width, video.height = probeSiteVideoDimensions(ctx, client, video)
		return video, nil
	}
	sample, _ := reader.Peek(512)
	if isVideoPlaylist(sample) {
		response.Body.Close()
		return nil, errVideoPlaylist
	}
	mediaType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if mediaType != "text/html" && mediaType != "application/xhtml+xml" && !strings.HasPrefix(http.DetectContentType(sample), "text/html") {
		response.Body.Close()
		return nil, errors.New("此地址未返回受支持的视频文件，请使用视频直链或可公开访问的播放页")
	}
	page := response.Request.URL
	links := pageVideoLinks(io.LimitReader(reader, maxVideoPageSize), page)
	response.Body.Close()
	origin := url.URL{Scheme: page.Scheme, Host: page.Host, Path: "/"}
	return resolveVideoLinks(ctx, client, links, origin.String())
}

func resolveVideoLinks(ctx context.Context, client *http.Client, links []videoCandidate, referer string) (*resolvedVideo, error) {
	if len(links) == 0 {
		return nil, errNoPageVideo
	}
	foundPlaylist := false
	foundOversized := false
	var best *resolvedVideo
	bestResolution, bestLongEdge := -1, 0
	for _, link := range links {
		if ctx.Err() != nil {
			if best != nil {
				best.response.Body.Close()
			}
			return nil, ctx.Err()
		}
		response, err := requestVideoSource(ctx, client, link.URL, videoSourceAccept, referer)
		if err != nil {
			continue
		}
		reader := bufio.NewReader(response.Body)
		if video := identifySiteVideo(response, reader); video != nil {
			if response.ContentLength > maxSiteVideoSize {
				foundOversized = true
				response.Body.Close()
				continue
			}
			video.width, video.height = probeSiteVideoDimensions(ctx, client, video)
			resolution, longEdge := link.quality, 0
			if video.height > 0 && video.width > 0 {
				resolution = min(video.width, video.height)
				longEdge = max(video.width, video.height)
			}
			if resolution > bestResolution || (resolution == bestResolution && longEdge > bestLongEdge) {
				if best != nil {
					best.response.Body.Close()
				}
				best, bestResolution, bestLongEdge = video, resolution, longEdge
				continue
			}
			response.Body.Close()
			continue
		}
		sample, _ := reader.Peek(512)
		foundPlaylist = foundPlaylist || isVideoPlaylist(sample)
		response.Body.Close()
	}
	if best != nil {
		return best, nil
	}
	if foundOversized {
		return nil, errSiteVideoTooLarge
	}
	if foundPlaylist {
		return nil, errVideoPlaylist
	}
	return nil, errVideoCandidatesUnavailable
}

func isVideoPlaylist(sample []byte) bool {
	return bytes.HasPrefix(bytes.TrimSpace(sample), []byte("#EXTM3U"))
}

func pageVideoLinks(reader io.Reader, page *url.URL) []videoCandidate {
	tokenizer := html.NewTokenizer(reader)
	var candidates, scriptCandidates []pageVideoCandidate
	inVideo := false
	var scriptType string
	base := page
	hasBase := false
	for {
		kind := tokenizer.Next()
		if kind == html.ErrorToken {
			break
		}
		if kind == html.EndTagToken {
			tag, _ := tokenizer.TagName()
			if string(tag) == "video" {
				inVideo = false
			}
			if string(tag) == "script" {
				scriptType = ""
			}
			continue
		}
		if kind == html.TextToken {
			if scriptType != "" && len(scriptCandidates) < 32 {
				scriptCandidates = append(scriptCandidates, scriptVideoLinks(scriptType, tokenizer.Text())...)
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
			candidates = appendVideoTagLinks(candidates, tag)
		case "source":
			if inVideo {
				candidates = appendVideoTagLinks(candidates, tag)
			}
		case "script":
			if kind == html.StartTagToken && htmlAttr(tag, "src") == "" {
				scriptType = "inline"
				if strings.EqualFold(htmlAttr(tag, "type"), "application/ld+json") {
					scriptType = "json-ld"
				}
			}
		case "meta":
			key := htmlAttr(tag, "property")
			if key == "" {
				key = htmlAttr(tag, "name")
			}
			switch strings.ToLower(key) {
			case "og:video", "og:video:url", "og:video:secure_url", "twitter:player:stream":
				if content := htmlAttr(tag, "content"); content != "" {
					candidates = append(candidates, pageVideoCandidate{link: content})
				}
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
	}
	seen := make(map[string]int)
	var links []videoCandidate
	for _, candidate := range append(candidates, scriptCandidates...) {
		if candidate.link == "" || len(candidate.link) > 4096 {
			continue
		}
		resolved, err := base.Parse(candidate.link)
		if err != nil {
			continue
		}
		link, err := parseVideoURL(resolved.String())
		if err != nil || link.String() == page.String() {
			continue
		}
		quality := candidate.quality
		if quality == 0 {
			quality = urlVideoQuality(link)
		}
		if index, ok := seen[link.String()]; ok {
			links[index].quality = max(links[index].quality, quality)
		} else {
			seen[link.String()] = len(links)
			links = append(links, videoCandidate{link, quality})
		}
	}
	if len(links) > 16 {
		slices.SortStableFunc(links, func(a, b videoCandidate) int { return b.quality - a.quality })
		links = links[:16]
	}
	return links
}

func appendVideoTagLinks(candidates []pageVideoCandidate, tag html.Token) []pageVideoCandidate {
	quality := 0
	for _, key := range []string{"data-height", "height", "data-res", "data-resolution", "res", "data-quality", "quality", "label", "size"} {
		if quality = videoQuality(htmlAttr(tag, key)); quality > 0 {
			break
		}
	}
	for _, attribute := range []string{"src", "data-src"} {
		if source := htmlAttr(tag, attribute); source != "" {
			candidates = append(candidates, pageVideoCandidate{source, quality})
		}
	}
	return candidates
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
