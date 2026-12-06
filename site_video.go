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
}

type siteVideoLibrary struct {
	root   *os.Root
	client *http.Client
	mu     sync.Mutex
	jobs   map[string]siteVideoJob
	active bool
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
		var job siteVideoJob
		if err != nil || json.Unmarshal(data, &job) != nil || job.ID != id {
			continue
		}
		if job.State == "running" {
			library.finishFailed(&job, errors.New("服务已重启，请重新提交视频网址"))
		} else if job.State != "done" && job.State != "failed" {
			continue
		}
		library.jobs[id] = job
	}
	return library, nil
}

func (job siteVideoJob) mediaPath() string {
	return filepath.Join(job.ID, "video"+path.Ext(job.Name))
}

func (library *siteVideoLibrary) save(job siteVideoJob) error {
	data, err := json.Marshal(job)
	if err != nil {
		return err
	}
	staged := filepath.Join(job.ID, "job.tmp")
	if err := library.root.WriteFile(staged, data, 0600); err != nil {
		return err
	}
	return library.root.Rename(staged, filepath.Join(job.ID, "job.json"))
}

func (library *siteVideoLibrary) finishFailed(job *siteVideoJob, failure error) {
	for _, name := range []string{filepath.Join(job.ID, "video.part"), job.mediaPath()} {
		if err := library.root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("clean interrupted website video %s: %v", job.ID, err)
		}
	}
	job.State, job.Error = "failed", failure.Error()
	if err := library.save(*job); err != nil {
		log.Printf("save failed website video %s: %v", job.ID, err)
	}
}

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
	if library.active {
		apiError(w, http.StatusTooManyRequests, "已有视频正在下载，请等待当前任务完成")
		return
	}
	if len(library.jobs) >= maxSiteVideoJobs {
		apiError(w, http.StatusConflict, "视频列表已满，请先删除不再需要的任务")
		return
	}
	var id [16]byte
	rand.Read(id[:])
	job := siteVideoJob{ID: hex.EncodeToString(id[:]), Source: target.Hostname(), State: "running", Created: time.Now()}
	if err := library.root.Mkdir(job.ID, 0700); err != nil {
		apiError(w, http.StatusInternalServerError, "无法创建视频任务")
		return
	}
	if err := library.save(job); err != nil {
		_ = library.root.RemoveAll(job.ID)
		apiError(w, http.StatusInternalServerError, "无法保存视频任务")
		return
	}
	library.jobs[job.ID] = job
	library.active = true
	library.work.Add(1)
	go a.runSiteVideo(job, target)
	writeJSON(w, http.StatusAccepted, job)
}

func (a *app) runSiteVideo(job siteVideoJob, target *url.URL) {
	library := a.siteVideos
	defer library.work.Done()
	ctx, cancel := context.WithTimeout(a.archiveCtx, time.Hour)
	defer cancel()
	err := a.storeSiteVideo(ctx, &job, target)
	a.diskMu.Lock()
	a.siteVideoSpace = 0
	a.diskMu.Unlock()
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = errors.New("视频下载超时，请重新提交")
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			err = errors.New("服务已停止，请重新提交视频网址")
		}
		library.finishFailed(&job, err)
	}
	library.mu.Lock()
	library.jobs[job.ID] = job
	library.active = false
	library.mu.Unlock()
}

func (a *app) storeSiteVideo(ctx context.Context, job *siteVideoJob, target *url.URL) error {
	library := a.siteVideos
	video, err := resolveSiteVideo(ctx, library.client, target)
	if err != nil {
		return err
	}
	defer video.response.Body.Close()
	if video.response.ContentLength > maxSiteVideoSize {
		return errors.New("单个视频大小上限为 8 GiB")
	}
	job.Name = video.name
	job.Total = max(0, video.response.ContentLength)
	_, job.DirectPreview = videoPreviewOptions(job.Name, 1)
	// Save the filename while the task is running so recovery can remove
	// an output that was renamed just before an interrupted commit.
	if err := library.save(*job); err != nil {
		return errors.New("无法保存视频任务")
	}
	if job.Total > 0 {
		if err := a.reserveSiteVideoSpace(ctx, uint64(job.Total)); err != nil {
			return err
		}
	}
	part := filepath.Join(job.ID, "video.part")
	file, err := library.root.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return errors.New("无法创建视频文件")
	}
	copyErr := a.copySiteVideo(ctx, file, video.reader, job)
	if copyErr == nil && file.Sync() != nil {
		copyErr = errors.New("无法保存视频文件，请检查磁盘空间")
	}
	closeErr := file.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil || library.root.Rename(part, job.mediaPath()) != nil {
		return errors.New("无法保存视频文件")
	}
	job.State = "done"
	job.Total = job.Bytes
	if err := library.save(*job); err != nil {
		return errors.New("无法保存视频任务")
	}
	return nil
}

func (a *app) reserveSiteVideoSpace(ctx context.Context, needed uint64) error {
	a.diskMu.Lock()
	defer a.diskMu.Unlock()
	tasks, err := a.downloadTasks(ctx)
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
				return errors.New("视频传输中断，请重新提交网址")
			}
			return nil
		}
		if readErr != nil {
			return errors.New("视频传输中断，请重新提交网址")
		}
	}
}

func (a *app) removeSiteVideo(w http.ResponseWriter, r *http.Request) {
	library := a.siteVideos
	if library == nil {
		apiError(w, http.StatusServiceUnavailable, "视频存储目录暂不可用")
		return
	}
	library.mu.Lock()
	defer library.mu.Unlock()
	job, ok := library.jobs[r.PathValue("id")]
	if !ok {
		apiError(w, http.StatusNotFound, "视频任务不存在")
		return
	}
	if job.State == "running" {
		apiError(w, http.StatusConflict, "视频下载完成后方可删除")
		return
	}
	if err := library.root.RemoveAll(job.ID); err != nil {
		log.Printf("remove website video %s: %v", job.ID, err)
		apiError(w, http.StatusInternalServerError, "无法删除视频文件")
		return
	}
	delete(library.jobs, job.ID)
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
