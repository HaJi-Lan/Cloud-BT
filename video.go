package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

type videoFormat struct {
	demuxer     string
	contentType string
}

var videoFormats = map[string]videoFormat{
	".mp4":  {"mov", "video/mp4"},
	".m4v":  {"mov", "video/mp4"},
	".webm": {"matroska", "video/webm"},
	".ogv":  {"ogg", "video/ogg"},
	".mkv":  {demuxer: "matroska"},
	".mov":  {demuxer: "mov"},
	".3gp":  {demuxer: "mov"},
	".avi":  {demuxer: "avi"},
	".flv":  {demuxer: "flv"},
	".wmv":  {demuxer: "asf"},
	".mpg":  {demuxer: "mpeg"},
	".mpeg": {demuxer: "mpeg"},
	".vob":  {demuxer: "mpeg"},
	".ts":   {demuxer: "mpegts"},
	".mts":  {demuxer: "mpegts"},
	".m2ts": {demuxer: "mpegts"},
}

func findMediaTool(name string) string {
	if executable, err := exec.LookPath(name); err == nil {
		return executable
	}
	if runtime.GOOS == "windows" {
		if executable, err := os.Executable(); err == nil {
			tool, _ := exec.LookPath(filepath.Join(filepath.Dir(executable), name+".exe"))
			return tool
		}
	}
	return ""
}

func (a *app) previewFile(w http.ResponseWriter, r *http.Request) {
	file, info, name := a.openCompletedFile(w, r)
	if file == nil {
		return
	}
	defer file.Close()
	a.serveVideo(w, r, file, info, name)
}

func videoPreviewOptions(name string, size int64) (preview bool, direct bool) {
	format, supported := videoFormats[strings.ToLower(path.Ext(name))]
	preview = supported && size > 0
	return preview, preview && format.contentType != ""
}

func (a *app) serveVideo(w http.ResponseWriter, r *http.Request, file *os.File, info os.FileInfo, name string) {
	format, supported := videoFormats[strings.ToLower(path.Ext(name))]
	if !supported || info.Size() == 0 {
		apiError(w, http.StatusUnsupportedMediaType, "此文件不支持视频预览")
		return
	}
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	if format.contentType != "" && r.URL.Query().Get("transcode") != "1" {
		w.Header().Set("Content-Type", format.contentType)
		http.ServeContent(w, r, path.Base(name), info.ModTime(), file)
		return
	}
	if a.ffmpeg == "" {
		apiError(w, http.StatusServiceUnavailable, "服务器需要安装 FFmpeg 才能预览此视频")
		return
	}
	if r.Method == http.MethodHead {
		if len(a.videoSlots) >= cap(a.videoSlots) {
			apiError(w, http.StatusTooManyRequests, "当前转码任务已满，请稍后重试")
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		return
	}
	select {
	case a.videoSlots <- struct{}{}:
		defer func() { <-a.videoSlots }()
	default:
		apiError(w, http.StatusTooManyRequests, "当前转码任务已满，请稍后重试")
		return
	}
	a.streamVideo(w, r, file, format)
}

func videoInputArgs(format videoFormat) []string {
	// Linux can reopen the inherited handle. The cache protocol gives older
	// Windows FFmpeg builds a seekable input backed by a temporary file.
	inputOptions := []string{"-protocol_whitelist", "cache,pipe", "-read_ahead_limit", "-1"}
	input := "cache:pipe:0"
	if runtime.GOOS == "linux" {
		inputOptions = []string{"-protocol_whitelist", "file"}
		input = "file:/proc/self/fd/0"
	}
	args := append(inputOptions, "-f", format.demuxer)
	if format.demuxer == "mov" {
		args = append(args, "-enable_drefs", "0", "-use_absolute_path", "0")
	}
	return append(args, "-i", input)
}

func (a *app) streamVideo(w http.ResponseWriter, r *http.Request, file *os.File, format videoFormat) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	workDir := ""
	if runtime.GOOS != "linux" {
		var err error
		workDir, err = os.MkdirTemp("", "cloud-bt-video-")
		if err != nil {
			log.Printf("create FFmpeg workspace: %v", err)
			apiError(w, http.StatusInternalServerError, "无法创建视频预览临时目录")
			return
		}
		defer os.RemoveAll(workDir)
	}
	copyVideo, copyAudio := false, false
	if a.ffprobe != "" && r.URL.Query().Get("reencode") != "1" {
		copyVideo, copyAudio = probeVideo(ctx, a.ffprobe, workDir, file, format)
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			apiError(w, http.StatusUnprocessableEntity, "无法读取视频文件")
			return
		}
	}
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-threads", "2"}
	args = append(args, videoInputArgs(format)...)
	args = append(args, "-map", "0:V:0", "-map", "0:a:0?", "-map_metadata", "-1")
	scale := "min(1,min(1920/iw,1080/ih))"
	resize := "scale=w='max(2,trunc(iw*" + scale + "/2)*2)':h='max(2,trunc(ih*" + scale + "/2)*2)'"
	if copyVideo {
		args = append(args, "-c:v", "copy")
	} else {
		args = append(args, "-filter_threads", "2", "-vf", resize,
			"-c:v", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p", "-threads", "2")
	}
	if copyAudio {
		args = append(args, "-c:a", "copy")
	} else {
		args = append(args, "-c:a", "aac", "-ac", "2")
	}
	args = append(args, "-movflags", "+frag_keyframe+empty_moov+default_base_moof",
		"-frag_duration", "1000000", "-f", "mp4", "pipe:1")
	cmd := exec.CommandContext(ctx, a.ffmpeg, args...)
	cmd.Stdin = file
	cmd.Stderr = os.Stderr
	cmd.Dir = workDir
	stdout, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		log.Printf("start FFmpeg: %v", err)
		apiError(w, http.StatusInternalServerError, "无法启动 FFmpeg")
		return
	}
	startup := time.AfterFunc(30*time.Second, cancel)
	defer startup.Stop()
	reader := bufio.NewReader(stdout)
	if _, err := reader.Peek(1); err != nil || !startup.Stop() {
		cancel()
		cmd.Wait()
		if r.Context().Err() == nil {
			apiError(w, http.StatusUnprocessableEntity, "FFmpeg 无法读取或转换此视频")
		}
		return
	}

	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("X-Accel-Buffering", "no")
	_, writeErr := io.Copy(w, reader)
	if writeErr != nil {
		cancel()
	}
	if err := cmd.Wait(); err != nil && ctx.Err() == nil {
		log.Printf("FFmpeg video preview: %v", err)
		panic(http.ErrAbortHandler)
	}
}

func probeVideo(ctx context.Context, executable, workDir string, file *os.File, format videoFormat) (copyVideo, copyAudio bool) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	args := []string{"-v", "error", "-max_streams", "64", "-show_entries",
		"stream=codec_type,codec_name,profile,pix_fmt,width,height,level,channels:stream_disposition=attached_pic", "-of", "json"}
	cmd := exec.CommandContext(ctx, executable, append(args, videoInputArgs(format)...)...)
	cmd.Stdin = file
	cmd.Dir = workDir
	data, err := cmd.Output()
	if err != nil {
		return false, false
	}
	var metadata struct {
		Streams []struct {
			Kind        string `json:"codec_type"`
			Codec       string `json:"codec_name"`
			Profile     string `json:"profile"`
			PixelFormat string `json:"pix_fmt"`
			Width       int    `json:"width"`
			Height      int    `json:"height"`
			Level       int    `json:"level"`
			Channels    int    `json:"channels"`
			Disposition struct {
				AttachedPicture int `json:"attached_pic"`
			} `json:"disposition"`
		} `json:"streams"`
	}
	if json.Unmarshal(data, &metadata) != nil {
		return false, false
	}
	var foundVideo, foundAudio bool
	for _, stream := range metadata.Streams {
		if stream.Kind == "video" && stream.Disposition.AttachedPicture == 0 && !foundVideo {
			foundVideo = true
			switch stream.Profile {
			case "Constrained Baseline", "Baseline", "Main", "High":
				copyVideo = stream.Codec == "h264" && stream.PixelFormat == "yuv420p" &&
					stream.Width > 0 && stream.Width <= 1920 && stream.Height > 0 && stream.Height <= 1080 &&
					stream.Level > 0 && stream.Level <= 42
			}
		}
		if stream.Kind == "audio" && !foundAudio {
			foundAudio = true
			copyAudio = stream.Codec == "aac" && stream.Profile == "LC" && stream.Channels >= 1 && stream.Channels <= 2
		}
	}
	return copyVideo, copyAudio
}
