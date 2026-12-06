package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWebsiteVideoDownloadsPublicPageMedia(t *testing.T) {
	// The response carries a media signature. Playback of real media is
	// exercised separately, while this test covers parsing and persistence.
	media := append([]byte("\x00\x00\x00\x18ftypisom"), bytes.Repeat([]byte{0}, 600)...)
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/watch":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<video><source src="/asset?key=a&amp;b=c"></video>`)
		case "/asset":
			if r.URL.Query().Get("key") != "a" || r.URL.Query().Get("b") != "c" {
				t.Error("media query was not decoded")
			}
			w.Header().Set("Content-Disposition", `attachment; filename="movie.bin"`)
			w.Write(media)
		default:
			http.NotFound(w, r)
		}
	}))
	defer source.Close()
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"result":"success","arguments":{"torrents":[]}}`)
	}))
	defer engine.Close()

	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	library, err := openSiteVideoLibrary(root)
	if err != nil {
		t.Fatal(err)
	}
	dialer := &net.Dialer{}
	library.client.Transport = &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "media.example:80" {
			return nil, fmt.Errorf("unexpected host %q", addr)
		}
		return dialer.DialContext(ctx, network, source.Listener.Addr().String())
	}}
	a := &app{siteVideos: library, rpc: newTransmission(engine.URL, "test"), downloadDir: dir,
		archiveCtx: context.Background(), username: "test", passwordHash: sha256.Sum256([]byte("test"))}

	request := func(method, path, body, byteRange string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.SetBasicAuth("test", "test")
		r.Header.Set("X-Cloud-BT", "1")
		r.Header.Set("Range", byteRange)
		w := httptest.NewRecorder()
		a.routes().ServeHTTP(w, r)
		return w
	}
	if w := request("POST", "/api/videos", "http://media.example/watch", ""); w.Code != http.StatusAccepted {
		t.Fatalf("submit: %d %s", w.Code, w.Body.String())
	}
	library.work.Wait()
	if err := library.root.Close(); err != nil {
		t.Fatal(err)
	}
	a.siteVideos, err = openSiteVideoLibrary(root)
	if err != nil {
		t.Fatal(err)
	}
	defer a.siteVideos.root.Close()
	var job siteVideoJob
	for _, stored := range a.siteVideos.jobs {
		job = stored
	}
	if job.State != "done" || job.Name != "movie.mp4" || job.Bytes != int64(len(media)) {
		t.Fatalf("stored job: %#v", job)
	}
	path := "/api/videos/" + job.ID
	if w := request("GET", path+"/preview", "", "bytes=0-11"); w.Code != http.StatusPartialContent || !bytes.Equal(w.Body.Bytes(), media[:12]) {
		t.Fatalf("preview range: %d", w.Code)
	}
	if w := request("GET", path+"/download", "", ""); w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), media) ||
		!strings.Contains(w.Header().Get("Content-Disposition"), "movie.mp4") {
		t.Fatalf("download: %d %s", w.Code, w.Header())
	}
	if w := request("POST", path+"/remove", "", ""); w.Code != http.StatusNoContent {
		t.Fatalf("remove: %d %s", w.Code, w.Body.String())
	}
	if _, err := a.siteVideos.root.Stat(job.ID); !os.IsNotExist(err) {
		t.Fatalf("removed files: %v", err)
	}
}

func TestWebsiteVideoOnlyFollowsPublicHTTPLinks(t *testing.T) {
	base, err := parseVideoURL("https://media.example/watch")
	if err != nil {
		t.Fatal(err)
	}
	links := pageVideoLinks(strings.NewReader(`
		<video src="file:///etc/test"><source src="http://127.0.0.1/test"></video>
		<video src="https://media.example:1234/clip"></video>
		<video src="/sample.mp4"><source src="/sample.mp4"></video>
		<meta property="og:video" content="https://[::1]/private">
	`), base)
	if len(links) != 1 || links[0].Path != "/sample.mp4" {
		t.Fatalf("resolved links: %v", links)
	}
	if response, err := newSiteVideoClient().Get("http://127.0.0.1"); err == nil {
		io.Copy(io.Discard, response.Body)
		response.Body.Close()
		t.Fatal("client accepted a local network destination")
	}
}

func TestPageVideoLinksReadsPlayerConfigAndVideoObject(t *testing.T) {
	page, err := parseVideoURL("https://media.example/playlist/page?private=test")
	if err != nil {
		t.Fatal(err)
	}
	links := pageVideoLinks(strings.NewReader(`
		<video data-src="/lazy.mp4"></video>
		<script>const flashvars = {
			tags: { template: "literal closing brace }", count: 2 },
			"video_alt_url": '/alternate.mp4', video_alt_url_text: '1080p',
			video_url: "https:\/\/media.example\/main.mp4?x=1\u0026y=2", video_url_height: 480,
			'video_alt_url2': 'http://127.0.0.1/internal',
		};</script>
		<script type="application/ld+json">{"@graph":[
			{"@type":"WebPage","contentUrl":"/page"},
			{"@type":["CreativeWork","VideoObject"],"contentUrl":"../structured.mp4"}
		]}</script>
		<script>const video_url = '/unrelated.mp4';</script>
	`), page)
	var got []string
	for _, link := range links {
		got = append(got, link.RequestURI())
	}
	if strings.Join(got, ",") != "/lazy.mp4,/main.mp4?x=1&y=2,/alternate.mp4,/structured.mp4" {
		t.Fatalf("video candidates: %v", got)
	}
	if links[1].quality != 480 || links[2].quality != 1080 {
		t.Fatalf("player quality hints: %v", links)
	}
}

type videoTestTransport func(*http.Request) (*http.Response, error)

func (transport videoTestTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func TestXPublicVideoResolution(t *testing.T) {
	target, err := parseVideoURL("https://x.com/account/status/2128723285957660861/video/1")
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: videoTestTransport(func(request *http.Request) (*http.Response, error) {
		switch request.URL.Hostname() {
		case "cdn.syndication.twimg.com":
			if token := request.URL.Query().Get("token"); token != "55rkxjid8je" {
				t.Fatalf("embed token: %q", token)
			}
			body := `{"__typename":"Tweet","mediaDetails":[{"video_info":{"variants":[
				{"content_type":"application/x-mpegURL","url":"https://video.twimg.com/stream.m3u8"},
				{"content_type":"video/mp4","bitrate":200,"url":"https://video.twimg.com/small.mp4"},
				{"content_type":"video/mp4","bitrate":1000,"url":"https://video.twimg.com/big.mp4"}
			]}}]}`
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
		case "video.twimg.com":
			media := []byte("\x00\x00\x00\x18ftypisom")
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(media)), Request: request}, nil
		default:
			return nil, fmt.Errorf("unexpected hostname %s", request.URL.Hostname())
		}
	})}
	video, err := resolveSiteVideo(context.Background(), client, target)
	if err != nil {
		t.Fatal(err)
	}
	video.response.Body.Close()
	if video.name != "big.mp4" {
		t.Fatalf("video name: %q", video.name)
	}
}

func testVideoAtom(name string, children ...[]byte) []byte {
	data := make([]byte, 8)
	copy(data[4:], name)
	for _, child := range children {
		data = append(data, child...)
	}
	binary.BigEndian.PutUint32(data, uint32(len(data)))
	return data
}

func testMP4(width, height int, fastStart bool) []byte {
	track := make([]byte, 84)
	binary.BigEndian.PutUint32(track[76:], uint32(width)<<16)
	binary.BigEndian.PutUint32(track[80:], uint32(height)<<16)
	format := testVideoAtom("ftyp", []byte("isom"))
	handler := testVideoAtom("hdlr", []byte("\x00\x00\x00\x00\x00\x00\x00\x00vide"))
	movie := testVideoAtom("moov", testVideoAtom("trak", testVideoAtom("tkhd", track), testVideoAtom("mdia", handler)))
	media := testVideoAtom("mdat", make([]byte, 8192))
	if fastStart {
		return bytes.Join([][]byte{format, movie, media}, nil)
	}
	return bytes.Join([][]byte{format, media, movie}, nil)
}

func TestWebsiteVideoChoosesActualResolution(t *testing.T) {
	page := `<!doctype html><video src="/default.mp4" height="1080"><source src="/other.mp4" label="480p"></video>`
	source := videoTestTransport(func(request *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch request.URL.Path {
		case "/watch":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, page)
		case "/default.mp4":
			http.ServeContent(w, request, "default.mp4", time.Time{}, bytes.NewReader(testMP4(854, 480, true)))
		case "/other.mp4":
			http.ServeContent(w, request, "other.mp4", time.Time{}, bytes.NewReader(testMP4(1920, 1080, false)))
		default:
			t.Fatalf("unexpected request %s", request.URL)
		}
		response := w.Result()
		response.Request = request
		return response, nil
	})
	target, _ := parseVideoURL("https://media.example/watch")
	video, err := resolveSiteVideo(context.Background(), &http.Client{Transport: source}, target)
	if err != nil {
		t.Fatal(err)
	}
	defer video.response.Body.Close()
	if video.name != "other.mp4" || video.width != 1920 || video.height != 1080 {
		t.Fatalf("selected %s (%d × %d)", video.name, video.width, video.height)
	}
	got, err := io.ReadAll(video.reader)
	if err != nil || !bytes.Equal(got, testMP4(1920, 1080, false)) {
		t.Fatalf("selected file contents changed after probing: %v", err)
	}
}

func TestMatroskaVideoDimensions(t *testing.T) {
	// EBML header, unknown-length Segment, Tracks, a video TrackEntry and its Video element.
	webm := []byte{
		0x1a, 0x45, 0xdf, 0xa3, 0x87, 0x42, 0x82, 0x84, 'w', 'e', 'b', 'm',
		0x18, 0x53, 0x80, 0x67, 0xff,
		0x16, 0x54, 0xae, 0x6b, 0x8f,
		0xae, 0x8d, 0x83, 0x81, 0x01, 0xe0, 0x88,
		0xb0, 0x82, 0x0f, 0x00, 0xba, 0x82, 0x08, 0x70,
	}
	if w, h := matroskaDimensions(webm); w != 3840 || h != 2160 {
		t.Fatalf("dimensions = %d × %d", w, h)
	}
	for length := range len(webm) {
		if w, h := matroskaDimensions(webm[:length]); w != 0 || h != 0 {
			t.Fatalf("truncated metadata (%d bytes) produced %d × %d", length, w, h)
		}
	}
}

func TestVideoProbeTimeoutKeepsPlayableCandidate(t *testing.T) {
	media := testMP4(1920, 1080, true)
	stalled, played := make(chan struct{}), make(chan struct{})
	client := &http.Client{Transport: videoTestTransport(func(request *http.Request) (*http.Response, error) {
		if request.URL.Path == "/slow" {
			close(stalled)
			<-request.Context().Done()
			return nil, request.Context().Err()
		}
		select {
		case <-stalled:
		case <-request.Context().Done():
			return nil, request.Context().Err()
		}
		close(played)
		w := httptest.NewRecorder()
		http.ServeContent(w, request, "valid.mp4", time.Time{}, bytes.NewReader(media))
		response := w.Result()
		response.Request = request
		return response, nil
	})}
	slow, _ := parseVideoURL("https://media.example/slow")
	valid, _ := parseVideoURL("https://media.example/valid.mp4")
	video, err := probeVideoLinks(context.Background(), client, []videoCandidate{{slow, 2160}, {valid, 1080}}, "", 150*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer video.response.Body.Close()
	if video.width != 1920 || video.response.Request.Context().Err() != nil {
		t.Fatal("the selected video lost its download context")
	}
	<-played
}

func TestWebsiteVideoPauseResumeCancel(t *testing.T) {
	for _, mode := range []string{"resume", "restart", "cancel", "cancel paused", "automatic retry", "retry exhaustion"} {
		t.Run(mode, func(t *testing.T) {
			media := testMP4(1920, 1080, true)
			half := int64(len(media) / 2)
			var sentFirst atomic.Bool
			rangeRequests := make(chan string, 2)
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("ETag", `"test-video"`)
				if rangeHeader := r.Header.Get("Range"); rangeHeader != "" {
					select {
					case rangeRequests <- rangeHeader:
					default:
					}
					if r.Header.Get("If-Range") != `"test-video"` {
						t.Error("resume omitted If-Range")
					}
					if mode == "restart" {
						r.Header.Del("Range")
					}
					if mode == "retry exhaustion" {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					if mode != "restart" && rangeHeader == fmt.Sprintf("bytes=%d-", half) {
						http.ServeContent(w, r, "clip.mp4", time.Time{}, bytes.NewReader(media))
						return
					}
				}
				w.Header().Set("Content-Type", "video/mp4")
				w.Header().Set("Content-Length", fmt.Sprint(len(media)))
				if !sentFirst.Swap(true) {
					w.Write(media[:half])
					w.(http.Flusher).Flush()
					if mode != "automatic retry" && mode != "retry exhaustion" {
						<-r.Context().Done()
					}
					return
				}
				w.Write(media)
			}))
			defer origin.Close()
			engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `{"result":"success","arguments":{"torrents":[]}}`)
			}))
			defer engine.Close()
			dir := t.TempDir()
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			ctx, stop := context.WithCancel(context.Background())
			a := &app{rpc: newTransmission(engine.URL, "test"), downloadDir: dir, archiveCtx: ctx,
				username: "test", passwordHash: sha256.Sum256([]byte("test"))}
			openLibrary := func() {
				t.Helper()
				library, err := openSiteVideoLibrary(root)
				if err != nil {
					t.Fatal(err)
				}
				dialer := &net.Dialer{}
				library.client.Transport = &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					return dialer.DialContext(ctx, network, origin.Listener.Addr().String())
				}}
				a.siteVideos = library
			}
			openLibrary()
			defer func() {
				stop()
				a.siteVideos.work.Wait()
				a.siteVideos.root.Close()
			}()
			routes := a.routes()
			request := func(method, path, body string, status int) *httptest.ResponseRecorder {
				t.Helper()
				r := httptest.NewRequest(method, path, strings.NewReader(body))
				r.SetBasicAuth("test", "test")
				r.Header.Set("X-Cloud-BT", "1")
				w := httptest.NewRecorder()
				routes.ServeHTTP(w, r)
				if w.Code != status {
					t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
				}
				if strings.Contains(w.Body.String(), "secret") {
					t.Fatal("private source query leaked")
				}
				return w
			}
			var job siteVideoJob
			w := request("POST", "/api/videos", "http://media.example/clip.mp4?token=secret", http.StatusAccepted)
			if err := json.Unmarshal(w.Body.Bytes(), &job); err != nil || job.ID == "" {
				t.Fatalf("submitted task: %v %s", err, w.Body.String())
			}
			part := filepath.Join(dir, siteVideoDirectory, job.partPath())
			path := "/api/videos/" + job.ID
			if mode == "automatic retry" || mode == "retry exhaustion" {
				a.siteVideos.work.Wait()
				select {
				case got := <-rangeRequests:
					if got != fmt.Sprintf("bytes=%d-", half) {
						t.Fatalf("automatic resume range = %s", got)
					}
				default:
					t.Fatal("automatic retry did not request a range")
				}
				if mode == "automatic retry" {
					if w := request("GET", path+"/download", "", http.StatusOK); !bytes.Equal(w.Body.Bytes(), media) {
						t.Fatal("automatically resumed media differs")
					}
				} else if job := a.siteVideos.jobs[job.ID]; job.State != "paused" || job.Bytes != half || job.Error == "" {
					t.Fatalf("retry exhaustion lost progress: %#v", job)
				}
				return
			}
			for deadline := time.Now().Add(5 * time.Second); ; {
				if info, err := os.Stat(part); err == nil && info.Size() == half {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("download did not write the first half")
				}
				time.Sleep(10 * time.Millisecond)
			}
			if mode != "cancel" {
				w = request("POST", path+"/pause", "", http.StatusOK)
				if err := json.Unmarshal(w.Body.Bytes(), &job); err != nil || job.State != "paused" || job.Bytes != half || a.siteVideoSpace != 0 {
					t.Fatalf("paused job: %#v (%v)", job, err)
				}
				a.siteVideos.work.Wait()
				a.siteVideos.root.Close()
				openLibrary()
				if stored := a.siteVideos.jobs[job.ID]; stored.State != "paused" || stored.Bytes != half {
					t.Fatalf("restored task: %#v", stored)
				}
			}
			if mode == "cancel" || mode == "cancel paused" {
				request("POST", path+"/cancel", "", http.StatusNoContent)
				request("GET", path+"/download", "", http.StatusNotFound)
				if _, err := os.Stat(filepath.Dir(part)); !os.IsNotExist(err) {
					t.Fatalf("canceled task directory still exists: %v", err)
				}
				return
			}
			request("POST", path+"/resume", "", http.StatusAccepted)
			a.siteVideos.work.Wait()
			select {
			case got := <-rangeRequests:
				if got != fmt.Sprintf("bytes=%d-", half) {
					t.Fatalf("resumed range: %s", got)
				}
			default:
				t.Fatal("no range requested")
			}
			w = request("GET", path+"/download", "", http.StatusOK)
			if !bytes.Equal(w.Body.Bytes(), media) {
				t.Fatal("incorrect resumed media")
			}
		})
	}
}
