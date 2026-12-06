package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	siteVideoDirectory = "视频解析"
	maxSiteVideoSize   = 8 << 30
	maxSiteVideoJobs   = 200
)

type siteVideoJob struct {
	ID            string    `json:"id"`
	Source        string    `json:"source"`
	Name          string    `json:"name,omitempty"`
	Bytes         int64     `json:"bytes"`
	Total         int64     `json:"total,omitempty"`
	State         string    `json:"state"`
	Error         string    `json:"error,omitempty"`
	Created       time.Time `json:"created"`
	DirectPreview bool      `json:"directPreview,omitempty"`
	Width         int       `json:"width,omitempty"`
	Height        int       `json:"height,omitempty"`
	Quality       int       `json:"quality,omitempty"`
	SourceURL     string    `json:"-"`
	MediaURL      string    `json:"-"`
	ETag          string    `json:"-"`
}

type storedSiteVideoJob struct {
	siteVideoJob
	SourceURL string `json:"sourceURL,omitempty"`
	MediaURL  string `json:"mediaURL,omitempty"`
	ETag      string `json:"etag,omitempty"`
}

type siteVideoDownload struct {
	id     string
	cancel context.CancelFunc
	done   chan struct{}
	action string
	job    siteVideoJob
	err    error
}

type siteVideoLibrary struct {
	root   *os.Root
	client *http.Client
	mu     sync.Mutex
	jobs   map[string]siteVideoJob
	active *siteVideoDownload
	work   sync.WaitGroup
}

func openSiteVideoLibrary(downloadRoot *os.Root) (*siteVideoLibrary, error) {
	info, err := downloadRoot.Lstat(siteVideoDirectory)
	if errors.Is(err, os.ErrNotExist) {
		if err := downloadRoot.Mkdir(siteVideoDirectory, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		info, err = downloadRoot.Lstat(siteVideoDirectory)
	}
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errors.New("video directory is not a regular directory")
	}
	root, err := downloadRoot.OpenRoot(siteVideoDirectory)
	if err != nil {
		return nil, err
	}
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		root.Close()
		return nil, err
	}
	library := &siteVideoLibrary{root: root, client: newSiteVideoClient(), jobs: make(map[string]siteVideoJob)}
	for _, entry := range entries {
		id := entry.Name()
		decoded, err := hex.DecodeString(id)
		if !entry.IsDir() || err != nil || len(decoded) != 16 {
			continue
		}
		data, err := root.ReadFile(filepath.Join(id, "job.json"))
		var stored storedSiteVideoJob
		if err != nil || json.Unmarshal(data, &stored) != nil || stored.ID != id {
			continue
		}
		job := stored.siteVideoJob
		job.SourceURL, job.MediaURL, job.ETag = stored.SourceURL, stored.MediaURL, stored.ETag
		if job.State == "running" && job.SourceURL != "" {
			// A crash can leave a renamed output before the completed record is saved.
			if err := root.Remove(job.mediaPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
				log.Printf("clean interrupted website video %s: %v", job.ID, err)
			}
			if err := library.pause(&job); err != nil {
				log.Printf("recover interrupted website video %s: %v", job.ID, err)
			}
		} else if job.State == "running" {
			library.finishFailed(&job, errors.New("服务已重启，请重新提交视频网址"))
		} else if job.State != "done" && job.State != "failed" && job.State != "paused" {
			continue
		}
		library.jobs[id] = job
	}
	return library, nil
}

func (job siteVideoJob) mediaPath() string {
	return filepath.Join(job.ID, "video"+path.Ext(job.Name))
}

func (job siteVideoJob) partPath() string {
	return filepath.Join(job.ID, "video.part")
}

func (library *siteVideoLibrary) save(job siteVideoJob) error {
	data, err := json.Marshal(storedSiteVideoJob{job, job.SourceURL, job.MediaURL, job.ETag})
	if err != nil {
		return err
	}
	staged := filepath.Join(job.ID, "job.tmp")
	if err := library.root.WriteFile(staged, data, 0600); err != nil {
		return err
	}
	return library.root.Rename(staged, filepath.Join(job.ID, "job.json"))
}

func (library *siteVideoLibrary) pause(job *siteVideoJob) error {
	job.State = "paused"
	job.Bytes = 0
	if info, err := library.root.Stat(job.partPath()); err == nil && info.Mode().IsRegular() {
		job.Bytes = info.Size()
	}
	return library.save(*job)
}

func (library *siteVideoLibrary) finishFailed(job *siteVideoJob, failure error) {
	for _, name := range []string{job.partPath(), job.mediaPath()} {
		if err := library.root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("clean interrupted website video %s: %v", job.ID, err)
		}
	}
	job.State, job.Error = "failed", failure.Error()
	job.SourceURL, job.MediaURL, job.ETag = "", "", ""
	if err := library.save(*job); err != nil {
		log.Printf("save failed website video %s: %v", job.ID, err)
	}
}

var errSiteVideoTooLarge = errors.New("单个视频大小上限为 8 GiB")

func (a *app) listSiteVideos(w http.ResponseWriter, r *http.Request) {
	library := a.siteVideos
	if library == nil {
		apiError(w, http.StatusServiceUnavailable, "视频存储目录暂不可用")
		return
	}
	library.mu.Lock()
	jobs := make([]siteVideoJob, 0, len(library.jobs))
	for _, job := range library.jobs {
		jobs = append(jobs, job)
	}
	library.mu.Unlock()
	slices.SortFunc(jobs, func(a, b siteVideoJob) int { return b.Created.Compare(a.Created) })
	writeJSON(w, http.StatusOK, jobs)
}

func (a *app) addSiteVideo(w http.ResponseWriter, r *http.Request) {
	library := a.siteVideos
	if library == nil {
		apiError(w, http.StatusServiceUnavailable, "视频存储目录暂不可用")
		return
	}
	data, ok := readBody(w, r, 4096)
	if !ok {
		return
	}
	target, err := parseVideoURL(strings.TrimSpace(string(data)))
	if err != nil {
		apiError(w, http.StatusBadRequest, err.Error())
		return
	}
	library.mu.Lock()
	defer library.mu.Unlock()
	if library.active != nil {
		apiError(w, http.StatusTooManyRequests, "已有视频正在下载，请先暂停或等待当前任务完成")
		return
	}
	if len(library.jobs) >= maxSiteVideoJobs {
		apiError(w, http.StatusConflict, "视频列表已满，请先删除不再需要的任务")
		return
	}
	var id [16]byte
	rand.Read(id[:])
	job := siteVideoJob{ID: hex.EncodeToString(id[:]), Source: target.Hostname(), SourceURL: target.String(), State: "running", Created: time.Now()}
	if err := library.root.Mkdir(job.ID, 0700); err != nil {
		apiError(w, http.StatusInternalServerError, "无法创建视频任务")
		return
	}
	if err := library.save(job); err != nil {
		_ = library.root.RemoveAll(job.ID)
		apiError(w, http.StatusInternalServerError, "无法保存视频任务")
		return
	}
	a.startSiteVideo(job, target)
	writeJSON(w, http.StatusAccepted, job)
}

// The caller holds the library mutex while installing a worker.
func (a *app) startSiteVideo(job siteVideoJob, target *url.URL) {
	library := a.siteVideos
	ctx, cancel := context.WithCancel(a.archiveCtx)
	download := &siteVideoDownload{id: job.ID, cancel: cancel, done: make(chan struct{})}
	library.jobs[job.ID] = job
	library.active = download
	library.work.Add(1)
	go a.runSiteVideo(ctx, download, job, target)
}

func (a *app) runSiteVideo(ctx context.Context, download *siteVideoDownload, job siteVideoJob, target *url.URL) {
	library := a.siteVideos
	defer library.work.Done()
	defer download.cancel()
	err := a.downloadSiteVideo(ctx, &job, target)
	library.mu.Lock()
	defer library.mu.Unlock()
	defer close(download.done)
	library.active = nil
	if download.action == "cancel" {
		download.err = library.deleteJob(job)
		if download.err == nil {
			return
		}
	}
	switch {
	case download.action != "" || errors.Is(ctx.Err(), context.Canceled):
		if err := library.pause(&job); err != nil {
			log.Printf("pause website video %s: %v", job.ID, err)
			download.err = errors.New("无法保存暂停状态")
		}
	case siteVideoRetryable(err) || (err != nil && job.Bytes > 0 && job.ETag != ""):
		job.Error = err.Error() + "，可点击「继续」重试"
		if err := library.pause(&job); err != nil {
			log.Printf("save interrupted website video %s: %v", job.ID, err)
		}
	case err != nil:
		library.finishFailed(&job, err)
	default:
		if err := library.complete(&job); err != nil {
			library.finishFailed(&job, err)
		}
	}
	library.jobs[job.ID] = job
	download.job = job
}

func siteVideoRetryable(err error) bool {
	return errors.Is(err, errVideoNetwork) || errors.Is(err, errVideoInterrupted)
}

func (a *app) downloadSiteVideo(ctx context.Context, job *siteVideoJob, target *url.URL) error {
	for attempt := 0; ; attempt++ {
		err := a.storeSiteVideo(ctx, job, target)
		a.diskMu.Lock()
		a.siteVideoSpace = 0
		a.diskMu.Unlock()
		if ctx.Err() != nil || !siteVideoRetryable(err) || attempt == 2 || (job.Bytes > 0 && job.ETag == "") {
			return err
		}
		job.Error = "连接中断，正在重试"
		a.siteVideos.mu.Lock()
		a.siteVideos.jobs[job.ID] = *job
		a.siteVideos.mu.Unlock()
		timer := time.NewTimer(time.Second << attempt)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
		job.Error = ""
	}
}

func (a *app) storeSiteVideo(ctx context.Context, job *siteVideoJob, target *url.URL) error {
	library := a.siteVideos
	video, err := resolveSiteVideo(ctx, library.client, target)
	if err != nil {
		return err
	}
	defer video.response.Body.Close()
	if video.response.ContentLength > maxSiteVideoSize {
		return errSiteVideoTooLarge
	}
	source := io.Reader(video.reader)
	flags := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	response, err := resumeVideoSource(ctx, library.client, video.response, *job)
	if err != nil {
		return err
	}
	if response != nil {
		defer response.Body.Close()
		video.response.Body.Close()
		source = response.Body
		flags = os.O_WRONLY | os.O_APPEND
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	total, offset := job.Total, job.Bytes
	if response == nil {
		total, offset = max(0, video.response.ContentLength), 0
	}
	// Reserve before replacing a partial download, so a disk-space error
	// leaves the previously downloaded bytes available.
	if total > offset {
		if err := a.reserveSiteVideoSpace(ctx, uint64(total-offset)); err != nil {
			return err
		}
	}
	file, err := library.root.OpenFile(job.partPath(), flags, 0600)
	if err != nil {
		return errors.New("无法打开视频文件")
	}
	defer file.Close()
	if flags&os.O_TRUNC != 0 {
		job.Bytes = 0
		job.Name = video.name
		job.Total = total
		job.MediaURL = video.response.Request.URL.String()
		job.ETag = strongVideoETag(video.response)
		job.Width, job.Height = video.width, video.height
		job.Quality = video.quality
		_, job.DirectPreview = videoPreviewOptions(job.Name, 1)
	}
	if err := library.save(*job); err != nil {
		return errors.New("无法保存视频任务")
	}
	copyErr := a.copySiteVideo(ctx, file, source, job)
	if copyErr != nil && ctx.Err() == nil && !siteVideoRetryable(copyErr) {
		return copyErr
	}
	syncErr := file.Sync()
	if closeErr := file.Close(); syncErr != nil || closeErr != nil {
		return errors.New("无法保存视频文件，请检查磁盘空间")
	}
	return copyErr
}

func (library *siteVideoLibrary) complete(job *siteVideoJob) error {
	if err := library.root.Rename(job.partPath(), job.mediaPath()); err != nil {
		return errors.New("无法保存视频文件")
	}
	job.State = "done"
	job.Error = ""
	job.Total = job.Bytes
	job.SourceURL, job.MediaURL, job.ETag = "", "", ""
	if err := library.save(*job); err != nil {
		return errors.New("无法保存视频任务")
	}
	return nil
}

func (a *app) reserveSiteVideoSpace(ctx context.Context, needed uint64) error {
	a.diskMu.Lock()
	defer a.diskMu.Unlock()
	tasks, err := a.diskDownloadTasks(ctx)
	if err != nil {
		return errors.New("无法检查下载任务占用的磁盘空间")
	}
	a.siteVideoSpace = 0
	if err := a.checkDownloadSpace(tasks, "", needed); err != nil {
		return err
	}
	a.siteVideoSpace = needed
	return nil
}

func (a *app) copySiteVideo(ctx context.Context, file *os.File, source io.Reader, job *siteVideoJob) error {
	buffer := make([]byte, 128<<10)
	nextUpdate := time.Time{}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, readErr := source.Read(buffer)
		if n > 0 {
			if job.Bytes+int64(n) > maxSiteVideoSize || (job.Total > 0 && job.Bytes+int64(n) > job.Total) {
				return errors.New("来源视频超过声明大小或单个视频的 8 GiB 上限")
			}
			a.diskMu.Lock()
			reserved := a.siteVideoSpace
			a.diskMu.Unlock()
			if reserved < uint64(n) {
				needed := max(uint64(n), min(uint64(16<<20), uint64(maxSiteVideoSize-job.Bytes)))
				if err := a.reserveSiteVideoSpace(ctx, needed); err != nil {
					// A small final chunk can still fit when the next reservation block cannot.
					if !errors.Is(err, errDiskFull) || a.reserveSiteVideoSpace(ctx, uint64(n)) != nil {
						return err
					}
				}
			}
			if _, err := file.Write(buffer[:n]); err != nil {
				return errors.New("无法写入视频文件，请检查磁盘空间")
			}
			job.Bytes += int64(n)
			a.diskMu.Lock()
			a.siteVideoSpace -= uint64(n)
			a.diskMu.Unlock()
			now := time.Now()
			if now.After(nextUpdate) {
				a.siteVideos.mu.Lock()
				a.siteVideos.jobs[job.ID] = *job
				a.siteVideos.mu.Unlock()
				nextUpdate = now.Add(time.Second)
			}
		}
		if errors.Is(readErr, io.EOF) {
			if job.Total > 0 && job.Bytes != job.Total {
				return errVideoInterrupted
			}
			return nil
		}
		if readErr != nil {
			return errVideoInterrupted
		}
	}
}

func (a *app) siteVideoAction(w http.ResponseWriter, r *http.Request) {
	library := a.siteVideos
	if library == nil {
		apiError(w, http.StatusServiceUnavailable, "视频存储目录暂不可用")
		return
	}
	library.mu.Lock()
	job, ok := library.jobs[r.PathValue("id")]
	if !ok {
		library.mu.Unlock()
		apiError(w, http.StatusNotFound, "视频任务不存在")
		return
	}
	action := r.PathValue("action")
	switch action {
	case "pause", "cancel":
		if active := library.active; active != nil && active.id == job.ID {
			if active.action != "" && active.action != action {
				library.mu.Unlock()
				apiError(w, http.StatusConflict, "视频任务正在处理另一项操作")
				return
			}
			active.action = action
			active.cancel()
			library.mu.Unlock()
			select {
			case <-r.Context().Done():
			case <-active.done:
				if active.err != nil {
					apiError(w, http.StatusInternalServerError, active.err.Error())
				} else if action == "pause" {
					writeJSON(w, http.StatusOK, active.job)
				} else {
					w.WriteHeader(http.StatusNoContent)
				}
			}
			return
		}
		if job.State == "paused" {
			if action == "pause" {
				library.mu.Unlock()
				writeJSON(w, http.StatusOK, job)
				return
			}
			err := library.deleteJob(job)
			library.mu.Unlock()
			writeSiteVideoDeletion(w, err)
			return
		}
	case "resume":
		if job.State == "paused" {
			a.resumeSiteVideo(w, job)
			library.mu.Unlock()
			return
		}
	case "remove":
		if job.State == "done" || job.State == "failed" {
			err := library.deleteJob(job)
			library.mu.Unlock()
			writeSiteVideoDeletion(w, err)
			return
		}
	default:
		library.mu.Unlock()
		apiError(w, http.StatusNotFound, "未知的视频任务操作")
		return
	}
	library.mu.Unlock()
	apiError(w, http.StatusConflict, "当前视频状态无法执行此操作")
}

func (a *app) resumeSiteVideo(w http.ResponseWriter, job siteVideoJob) {
	library := a.siteVideos
	if library.active != nil {
		apiError(w, http.StatusTooManyRequests, "已有视频正在下载，请先暂停或等待当前任务完成")
		return
	}
	target, err := parseVideoURL(job.SourceURL)
	if err != nil {
		apiError(w, http.StatusConflict, "无法恢复视频来源，请重新提交视频网址")
		return
	}
	job.State = "running"
	job.Error = ""
	if err := library.save(job); err != nil {
		apiError(w, http.StatusInternalServerError, "无法保存视频任务")
		return
	}
	a.startSiteVideo(job, target)
	writeJSON(w, http.StatusAccepted, job)
}

func (library *siteVideoLibrary) deleteJob(job siteVideoJob) error {
	if err := library.root.RemoveAll(job.ID); err != nil {
		log.Printf("remove website video %s: %v", job.ID, err)
		return errors.New("无法删除视频文件")
	}
	delete(library.jobs, job.ID)
	return nil
}

func writeSiteVideoDeletion(w http.ResponseWriter, err error) {
	if err != nil {
		apiError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *app) serveSiteVideo(w http.ResponseWriter, r *http.Request) {
	library := a.siteVideos
	if library == nil {
		apiError(w, http.StatusServiceUnavailable, "视频存储目录暂不可用")
		return
	}
	library.mu.Lock()
	job, ok := library.jobs[r.PathValue("id")]
	library.mu.Unlock()
	if !ok || job.State != "done" {
		apiError(w, http.StatusNotFound, "视频文件尚未下载完成或已删除")
		return
	}
	file, err := library.root.Open(job.mediaPath())
	if err != nil {
		apiError(w, http.StatusNotFound, "视频文件暂不可用")
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != job.Bytes {
		apiError(w, http.StatusNotFound, "视频文件暂不可用")
		return
	}
	if strings.HasSuffix(r.Pattern, "/preview") {
		a.serveVideo(w, r, file, info, job.Name)
	} else {
		serveAttachment(w, r, file, info, job.Name)
	}
}
