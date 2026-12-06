package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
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
