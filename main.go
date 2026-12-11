package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata"
)

// Install frontend dependencies with npm --prefix web ci before regenerating.
//
//go:generate npm --prefix web run build
//go:embed web/dist
var assets embed.FS

const maxTorrentSize = 8 << 20

var topicPattern = regexp.MustCompile(`(?i)^(urn:btih:([a-f0-9]{40}|[a-z2-7]{32})|urn:btmh:1220[a-f0-9]{64})$`)

type app struct {
	rpc            *transmission
	downloadDir    string
	downloadRoot   *os.Root
	passwordHash   [sha256.Size]byte
	username       string
	trackerFile    string
	trackerMu      sync.Mutex
	refreshMu      sync.Mutex
	transferMu     sync.Mutex
	feedClient     *http.Client
	portZone       *time.Location
	ffmpeg         string
	ffprobe        string
	videoSlots     chan struct{}
	archiveTool    string
	taskDataMu     sync.Mutex
	diskMu         sync.Mutex
	archiveSpace   uint64
	siteVideoSpace uint64
	siteVideos     *siteVideoLibrary
	metadataPath   string
	archiveMu      sync.Mutex
	archiveJob     archiveJob
	archiveWG      sync.WaitGroup
	archiveCtx     context.Context
}

type torrent struct {
	Hash         string  `json:"hashString"`
	Name         string  `json:"name"`
	Status       int     `json:"status"`
	Progress     float64 `json:"percentDone"`
	Metadata     float64 `json:"metadataPercentComplete"`
	Size         int64   `json:"totalSize"`
	RateDownload int64   `json:"rateDownload"`
	RateUpload   int64   `json:"rateUpload"`
	DiskState    string  `json:"diskState,omitempty"`
	Error        string  `json:"errorString"`
}

type torrentFile struct {
	Name           string `json:"name"`
	Length         int64  `json:"length"`
	BytesCompleted int64  `json:"bytesCompleted"`
	Preview        bool   `json:"preview,omitempty"`
	DirectPreview  bool   `json:"directPreview,omitempty"`
	Archive        bool   `json:"archive,omitempty"`
	ArchiveState   string `json:"archiveState,omitempty"`
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	password, rpcPassword := os.Getenv("CLOUDBT_PASSWORD"), os.Getenv("CLOUDBT_RPC_PASSWORD")
	if password == "" || rpcPassword == "" {
		return errors.New("set CLOUDBT_PASSWORD and CLOUDBT_RPC_PASSWORD")
	}
	username := os.Getenv("CLOUDBT_USERNAME")
	if username == "" {
		username = "admin"
	}
	webPort, err := port("CLOUDBT_PORT", "8080")
	if err != nil {
		return err
	}
	rpcPort, err := port("CLOUDBT_RPC_PORT", "19091")
	if err != nil {
		return err
	}
	zone := os.Getenv("CLOUDBT_TIMEZONE")
	if zone == "" {
		zone = "Asia/Shanghai"
	}
	portZone, err := time.LoadLocation(zone)
	if err != nil {
		return fmt.Errorf("CLOUDBT_TIMEZONE: %w", err)
	}
	dir := os.Getenv("CLOUDBT_DOWNLOAD_DIR")
	if !filepath.IsAbs(dir) {
		return errors.New("CLOUDBT_DOWNLOAD_DIR must be an absolute path")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	service := &app{
		rpc:          newTransmission("http://127.0.0.1:"+rpcPort+"/transmission/rpc", rpcPassword),
		downloadDir:  filepath.Clean(dir),
		downloadRoot: root,
		passwordHash: sha256.Sum256([]byte(password)),
		username:     username,
		trackerFile:  filepath.Join(filepath.Dir(filepath.Clean(dir)), "panel", "trackers.txt"),
		feedClient:   newTrackerFeedClient(),
		portZone:     portZone,
		ffmpeg:       findMediaTool("ffmpeg"),
		ffprobe:      findMediaTool("ffprobe"),
		videoSlots:   make(chan struct{}, 2),
		archiveTool:  findArchiveTool(),
		archiveCtx:   ctx,
	}
	service.metadataPath = filepath.Join(filepath.Dir(service.trackerFile), "magnet-metadata")
	service.siteVideos, err = openSiteVideoLibrary(root)
	if err != nil {
		log.Printf("open website video library: %v", err)
	} else {
		defer service.siteVideos.root.Close()
	}
	defer func() {
		stop()
		service.archiveWG.Wait()
		if service.siteVideos != nil {
			service.siteVideos.work.Wait()
		}
	}()
	server := &http.Server{
		Addr:              "127.0.0.1:" + webPort,
		Handler:           service.routes(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       45 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	listener, err := net.Listen("tcp", server.Addr)
	if err != nil {
		return err
	}
	go service.restoreSettings(ctx)
	go service.rotatePeerPortDaily(ctx)
	go service.refreshTrackerFeedsDaily(ctx)
	go service.startReadyMagnets(ctx)
	result := make(chan error, 1)
	go func() { result <- server.Serve(listener) }()
	log.Printf("Cloud BT listening on %s", listener.Addr())
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return server.Shutdown(shutdown)
	}
}

func port(name, fallback string) (string, error) {
	value := os.Getenv(name)
	if value == "" {
		return fallback, nil
	}
	number, err := strconv.ParseUint(value, 10, 16)
	if err != nil || number == 0 {
		return "", fmt.Errorf("invalid port in %s", name)
	}
	return strconv.FormatUint(number, 10), nil
}

func (a *app) routes() http.Handler {
	mux := http.NewServeMux()
	web, err := fs.Sub(assets, "web/dist")
	if err != nil {
		panic(err)
	}
	static := http.FileServerFS(web)
	mux.Handle("GET /{$}", static)
	mux.Handle("GET /assets/{name}", static)
	mux.HandleFunc("GET /api/tasks", a.listTasks)
	mux.HandleFunc("POST /api/magnet", a.addMagnet)
	mux.HandleFunc("POST /api/torrent", a.addTorrent)
	mux.HandleFunc("POST /api/tasks/{hash}/{action}", a.taskAction)
	mux.HandleFunc("GET /api/tasks/{hash}/files", a.listFiles)
	mux.HandleFunc("GET /api/tasks/{hash}/files/{index}", a.downloadFile)
	mux.HandleFunc("GET /api/tasks/{hash}/files/{index}/preview", a.previewFile)
	mux.HandleFunc("GET /api/tasks/{hash}/files/{index}/archive", a.archiveFile)
	mux.HandleFunc("POST /api/tasks/{hash}/files/{index}/archive", a.archiveFile)
	mux.HandleFunc("GET /api/tasks/{hash}/files/{index}/archive/download", a.downloadArchiveFile)
	mux.HandleFunc("GET /api/tasks/{hash}/files/{index}/archive/preview", a.previewArchiveFile)
	mux.HandleFunc("GET /api/trackers", a.listTrackers)
	mux.HandleFunc("POST /api/trackers", a.saveTrackers)
	mux.HandleFunc("POST /api/trackers/subscriptions", a.addTrackerFeed)
	mux.HandleFunc("POST /api/trackers/subscriptions/{id}/remove", a.removeTrackerFeed)
	mux.HandleFunc("POST /api/trackers/refresh", a.refreshTrackerFeeds)
	mux.HandleFunc("GET /api/transfer", a.getTransferSettings)
	mux.HandleFunc("POST /api/transfer", a.saveTransferSettings)
	mux.HandleFunc("GET /api/peer-port", a.getPeerPort)
	mux.HandleFunc("GET /api/disk-space", a.getDiskSpace)
	mux.HandleFunc("GET /api/videos", a.listSiteVideos)
	mux.HandleFunc("POST /api/videos", a.addSiteVideo)
	mux.HandleFunc("POST /api/videos/{id}/{action}", a.siteVideoAction)
	mux.HandleFunc("GET /api/videos/{id}/preview", a.serveSiteVideo)
	mux.HandleFunc("GET /api/videos/{id}/download", a.serveSiteVideo)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
		user, pass, ok := r.BasicAuth()
		hash := sha256.Sum256([]byte(pass))
		if !ok || user != a.username || subtle.ConstantTimeCompare(hash[:], a.passwordHash[:]) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="Cloud BT", charset="UTF-8"`)
			apiError(w, http.StatusUnauthorized, "请登录")
			return
		}
		if r.Method == http.MethodPost && r.Header.Get("X-Cloud-BT") != "1" {
			apiError(w, http.StatusForbidden, "请求缺少操作标记")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (a *app) listTasks(w http.ResponseWriter, r *http.Request) {
	args := map[string]any{"fields": []string{
		"hashString", "name", "status", "percentDone", "metadataPercentComplete",
		"totalSize", "rateDownload", "rateUpload", "errorString", "downloadDir", "labels",
	}}
	var result struct {
		Torrents []struct {
			torrent
			Directory string   `json:"downloadDir"`
			Labels    []string `json:"labels"`
		} `json:"torrents"`
	}
	if err := a.rpc.call(r.Context(), "torrent-get", args, &result); err != nil {
		reportRPCError(w, err)
		return
	}
	tasks := make([]torrent, 0, len(result.Torrents))
	for _, entry := range result.Torrents {
		if entry.Directory == a.metadataPath {
			entry.Error = ""
			switch {
			case slices.Contains(entry.Labels, metadataPaused):
				entry.DiskState = "已暂停"
			case entry.Metadata < 1:
				entry.DiskState = "正在获取种子信息"
			default:
				entry.DiskState = "等待磁盘空间"
			}
		}
		tasks = append(tasks, entry.torrent)
	}
	writeJSON(w, http.StatusOK, tasks)
}

func validMagnet(link string) bool {
	if !strings.HasPrefix(link, "magnet:?") {
		return false
	}
	parsed, err := url.Parse(link)
	if err != nil || parsed.Fragment != "" {
		return false
	}
	query, err := url.ParseQuery(parsed.RawQuery)
	if err != nil {
		return false
	}
	for _, topic := range query["xt"] {
		if topicPattern.MatchString(topic) {
			return true
		}
	}
	return false
}

func normalizeMagnet(link string) string {
	link = strings.TrimSpace(link)
	if topicPattern.MatchString("urn:btih:" + link) {
		return "magnet:?xt=urn:btih:" + link
	}
	return link
}

func (a *app) addMagnet(w http.ResponseWriter, r *http.Request) {
	data, ok := readBody(w, r, 16<<10)
	if !ok {
		return
	}
	link := normalizeMagnet(string(data))
	if !validMagnet(link) {
		apiError(w, http.StatusBadRequest, "请输入有效的磁力链接")
		return
	}
	a.add(w, r, map[string]any{"filename": link}, true)
}

func (a *app) addTorrent(w http.ResponseWriter, r *http.Request) {
	data, ok := readBody(w, r, maxTorrentSize)
	if !ok {
		return
	}
	if len(data) == 0 || data[0] != 'd' {
		apiError(w, http.StatusBadRequest, "请选择有效的 .torrent 文件")
		return
	}
	a.add(w, r, map[string]any{"metainfo": base64.StdEncoding.EncodeToString(data)}, false)
}

func readBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err == nil {
		return data, true
	}
	var limitErr *http.MaxBytesError
	if errors.As(err, &limitErr) {
		apiError(w, http.StatusRequestEntityTooLarge, "提交内容超过大小限制")
	} else {
		apiError(w, http.StatusBadRequest, "无法读取提交内容")
	}
	return nil, false
}

func (a *app) add(w http.ResponseWriter, r *http.Request, args map[string]any, magnet bool) {
	a.taskDataMu.Lock()
	defer a.taskDataMu.Unlock()
	ctx := r.Context()
	args["download-dir"] = a.downloadDir
	args["paused"] = !magnet
	if magnet {
		if err := a.prepareMetadataPath(ctx); err != nil {
			reportDownloadError(w, err)
			return
		}
		args["download-dir"] = a.metadataPath
	}
	var result struct {
		Added     *torrent `json:"torrent-added"`
		Duplicate *torrent `json:"torrent-duplicate"`
	}
	if err := a.rpc.call(ctx, "torrent-add", args, &result); err != nil {
		reportRPCError(w, err)
		return
	}
	if result.Duplicate != nil {
		apiError(w, http.StatusConflict, "该任务已存在")
		return
	}
	if result.Added == nil {
		apiError(w, http.StatusBadGateway, "下载引擎未返回新任务")
		return
	}
	if !magnet {
		if err := a.setDownloadRunning(ctx, result.Added.Hash, true); err != nil {
			if errors.Is(err, errDiskFull) {
				apiError(w, http.StatusInsufficientStorage, "任务已添加并暂停。请释放下载盘空间后点击「继续」")
				return
			}
			reportDownloadError(w, err)
			return
		}
	}
	writeJSON(w, http.StatusCreated, result.Added)
}

func (a *app) taskAction(w http.ResponseWriter, r *http.Request) {
	hash := r.PathValue("hash")
	if !validHash(hash) {
		apiError(w, http.StatusBadRequest, "无效的任务编号")
		return
	}
	switch r.PathValue("action") {
	case "pause", "resume":
		a.taskDataMu.Lock()
		err := a.setDownloadRunning(r.Context(), hash, r.PathValue("action") == "resume")
		a.taskDataMu.Unlock()
		if err != nil {
			reportDownloadError(w, err)
			return
		}
	case "remove":
		a.removeTask(w, r, hash)
		return
	default:
		apiError(w, http.StatusNotFound, "未知操作")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *app) removeTask(w http.ResponseWriter, r *http.Request, hash string) {
	a.taskDataMu.Lock()
	defer a.taskDataMu.Unlock()
	if r.Context().Err() != nil {
		return
	}
	directory := taskArchiveDirectory(hash)
	a.archiveMu.Lock()
	job := a.archiveJob
	a.archiveMu.Unlock()
	if job.running && strings.HasPrefix(job.destination, directory+string(filepath.Separator)) {
		job.cancel()
		<-job.done
	}
	if err := a.downloadRoot.RemoveAll(directory); err != nil {
		log.Printf("Delete extracted files for %s: %v", hash, err)
		apiError(w, http.StatusInternalServerError, "无法删除解压文件，请重试")
		return
	}
	a.archiveMu.Lock()
	if strings.HasPrefix(a.archiveJob.destination, directory+string(filepath.Separator)) {
		a.archiveJob = archiveJob{}
	}
	a.archiveMu.Unlock()
	args := map[string]any{"ids": []string{hash}, "delete-local-data": true}
	if err := a.rpc.call(context.WithoutCancel(r.Context()), "torrent-remove", args, nil); err != nil {
		reportRPCError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func validHash(hash string) bool {
	if len(hash) != 40 && len(hash) != 64 {
		return false
	}
	_, err := hex.DecodeString(hash)
	return err == nil
}

type taskFiles struct {
	Directory string        `json:"downloadDir"`
	Metadata  float64       `json:"metadataPercentComplete"`
	Files     []torrentFile `json:"files"`
}

func (a *app) getTaskFiles(w http.ResponseWriter, r *http.Request) (taskFiles, bool) {
	hash := r.PathValue("hash")
	if !validHash(hash) {
		apiError(w, http.StatusBadRequest, "无效的任务编号")
		return taskFiles{}, false
	}
	args := map[string]any{
		"ids":    []string{hash},
		"fields": []string{"downloadDir", "metadataPercentComplete", "files"},
	}
	var result struct {
		Torrents []taskFiles `json:"torrents"`
	}
	if err := a.rpc.call(r.Context(), "torrent-get", args, &result); err != nil {
		reportRPCError(w, err)
		return taskFiles{}, false
	}
	if len(result.Torrents) != 1 {
		apiError(w, http.StatusNotFound, "任务不存在")
		return taskFiles{}, false
	}
	return result.Torrents[0], true
}

func (a *app) listFiles(w http.ResponseWriter, r *http.Request) {
	task, ok := a.getTaskFiles(w, r)
	if ok {
		a.archiveMu.Lock()
		job := a.archiveJob
		a.archiveMu.Unlock()
		for index := range task.Files {
			item := &task.Files[index]
			if item.Length <= 0 || item.BytesCompleted != item.Length {
				continue
			}
			item.Preview, item.DirectPreview = videoPreviewOptions(item.Name, item.Length)
			item.Archive = archiveExtension(item.Name)
			if item.Archive && task.Metadata >= 1 && filepath.Clean(task.Directory) == a.downloadDir {
				destination := archiveDestination(r.PathValue("hash"), index, item.Name)
				if job.running && job.destination == destination {
					item.ArchiveState = "running"
				} else if info, err := a.downloadRoot.Lstat(destination); err == nil && info.IsDir() {
					item.ArchiveState = "done"
				}
			}
		}
		writeJSON(w, http.StatusOK, task.Files)
	}
}

func (a *app) downloadFile(w http.ResponseWriter, r *http.Request) {
	file, info, name := a.openCompletedFile(w, r)
	if file == nil {
		return
	}
	defer file.Close()
	serveAttachment(w, r, file, info, path.Base(name))
}

func serveAttachment(w http.ResponseWriter, r *http.Request, file *os.File, info os.FileInfo, name string) {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	http.ServeContent(w, r, name, info.ModTime(), file)
}

func (a *app) openCompletedFile(w http.ResponseWriter, r *http.Request) (*os.File, os.FileInfo, string) {
	index, err := strconv.Atoi(r.PathValue("index"))
	if err != nil || index < 0 {
		apiError(w, http.StatusBadRequest, "无效的文件编号")
		return nil, nil, ""
	}
	task, ok := a.getTaskFiles(w, r)
	if !ok {
		return nil, nil, ""
	}
	if task.Metadata < 1 || index >= len(task.Files) || filepath.Clean(task.Directory) != a.downloadDir {
		apiError(w, http.StatusNotFound, "文件尚不可用")
		return nil, nil, ""
	}
	item := task.Files[index]
	if item.BytesCompleted != item.Length {
		apiError(w, http.StatusConflict, "文件尚未下载完成")
		return nil, nil, ""
	}
	localName, err := filepath.Localize(item.Name)
	if err != nil || localName == "." {
		apiError(w, http.StatusNotFound, "无效的文件路径")
		return nil, nil, ""
	}
	// Check the node type before open, since opening a named pipe can block.
	info, err := a.downloadRoot.Stat(localName)
	if err != nil || !info.Mode().IsRegular() || info.Size() != item.Length {
		apiError(w, http.StatusNotFound, "文件尚不可用")
		return nil, nil, ""
	}
	file, err := a.downloadRoot.Open(localName)
	if err != nil {
		apiError(w, http.StatusNotFound, "文件尚不可用")
		return nil, nil, ""
	}
	info, err = file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != item.Length {
		file.Close()
		apiError(w, http.StatusNotFound, "文件尚不可用")
		return nil, nil, ""
	}
	return file, info, item.Name
}

func reportRPCError(w http.ResponseWriter, err error) {
	var rejected rpcError
	if errors.As(err, &rejected) {
		apiError(w, http.StatusBadRequest, "下载引擎拒绝请求："+rejected.Error())
		return
	}
	log.Printf("Transmission RPC: %v", err)
	apiError(w, http.StatusBadGateway, "暂时无法连接下载引擎")
}

func apiError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(data); err != nil {
		log.Printf("write JSON: %v", err)
	}
}
