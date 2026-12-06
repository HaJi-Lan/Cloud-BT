package main

import (
	"context"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const metadataPaused = "cloud-bt:metadata-paused"

var (
	errDiskFull  = errors.New("下载盘空间不足。请释放空间后再继续任务")
	errDiskRead  = errors.New("暂时无法读取下载盘空间")
	errTaskGone  = errors.New("任务不存在")
	errTaskSize  = errors.New("正在获取种子信息，请稍后重试")
	errTaskBusy  = errors.New("任务正在暂停，请稍后重试")
	errMagnetDir = errors.New("磁力下载暂不可用，请检查服务器的下载目录配置")
)

type diskSpace struct {
	Available  uint64  `json:"available"`
	Total      uint64  `json:"total"`
	Assignable *uint64 `json:"assignable,omitempty"`
}

func (a *app) getDiskSpace(w http.ResponseWriter, r *http.Request) {
	a.diskMu.Lock()
	defer a.diskMu.Unlock()
	space, err := downloadDiskSpace(a.downloadDir)
	if err != nil {
		apiError(w, http.StatusServiceUnavailable, "暂时无法读取下载盘空间")
		return
	}
	if tasks, err := a.diskDownloadTasks(r.Context()); err == nil {
		// Sample free space after checking allocations so new allocations are
		// never credited against an older, larger free-space reading.
		if current, err := downloadDiskSpace(a.downloadDir); err == nil {
			space = current
			available := a.assignableDiskSpace(space, tasks, "")
			space.Assignable = &available
		}
	}
	writeJSON(w, http.StatusOK, space)
}

type downloadTask struct {
	Hash      string   `json:"hashString"`
	Directory string   `json:"downloadDir"`
	Status    int      `json:"status"`
	Metadata  float64  `json:"metadataPercentComplete"`
	Remaining *uint64  `json:"leftUntilDone"`
	Labels    []string `json:"labels"`
	Allocated uint64   `json:"-"`
}

func (a *app) downloadTasks(ctx context.Context) ([]downloadTask, error) {
	var result struct {
		Tasks []downloadTask `json:"torrents"`
	}
	args := map[string]any{"fields": []string{
		"hashString", "downloadDir", "status", "metadataPercentComplete", "leftUntilDone", "labels",
	}}
	err := a.rpc.call(ctx, "torrent-get", args, &result)
	return result.Tasks, err
}

func (a *app) diskDownloadTasks(ctx context.Context) ([]downloadTask, error) {
	tasks, err := a.downloadTasks(ctx)
	if err != nil || a.downloadRoot == nil || !supportsAllocationCheck {
		return tasks, err
	}
	ids := make([]string, 0, len(tasks))
	for _, task := range tasks {
		if task.Directory == a.downloadDir && task.Metadata >= 1 && task.Remaining != nil && *task.Remaining > 0 {
			ids = append(ids, task.Hash)
		}
	}
	if len(ids) == 0 {
		return tasks, nil
	}
	var details struct {
		Torrents []struct {
			Hash  string `json:"hashString"`
			Files []struct {
				Name      string `json:"name"`
				Length    uint64 `json:"length"`
				Completed uint64 `json:"bytesCompleted"`
			} `json:"files"`
			Stats []struct {
				Wanted bool `json:"wanted"`
			} `json:"fileStats"`
		} `json:"torrents"`
	}
	args := map[string]any{"ids": ids, "fields": []string{"hashString", "files", "fileStats"}}
	if err := a.rpc.call(ctx, "torrent-get", args, &details); err != nil {
		return tasks, nil
	}
	byHash := make(map[string]*downloadTask, len(tasks))
	for i := range tasks {
		byHash[tasks[i].Hash] = &tasks[i]
	}
	claimed := make(map[string]bool)
	for _, torrent := range details.Torrents {
		task := byHash[torrent.Hash]
		if task == nil || task.Remaining == nil || len(torrent.Files) != len(torrent.Stats) {
			continue
		}
		for i, file := range torrent.Files {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if !torrent.Stats[i].Wanted || file.Completed >= file.Length || !filepath.IsLocal(file.Name) {
				continue
			}
			name := filepath.Clean(file.Name)
			key := strings.TrimSuffix(name, ".part")
			if claimed[key] {
				continue
			}
			claimed[key] = true
			allocated := allocatedDownloadFile(a.downloadRoot, name, file.Length)
			if allocated > file.Completed {
				task.Allocated += min(*task.Remaining-task.Allocated, allocated-file.Completed)
			}
		}
	}
	return tasks, nil
}

func (task downloadTask) unallocated() uint64 {
	return *task.Remaining - min(*task.Remaining, task.Allocated)
}

func reportDownloadError(w http.ResponseWriter, err error) {
	switch err {
	case errDiskFull:
		apiError(w, http.StatusInsufficientStorage, err.Error())
	case errDiskRead, errMagnetDir:
		apiError(w, http.StatusServiceUnavailable, err.Error())
	case errTaskGone:
		apiError(w, http.StatusNotFound, err.Error())
	case errTaskSize, errTaskBusy:
		apiError(w, http.StatusConflict, err.Error())
	default:
		reportRPCError(w, err)
	}
}

func (a *app) prepareMetadataPath(ctx context.Context) error {
	var settings struct {
		IncompleteDir bool `json:"incomplete-dir-enabled"`
	}
	if err := a.rpc.call(ctx, "session-get", nil, &settings); err != nil {
		return err
	}
	if settings.IncompleteDir {
		return errMagnetDir
	}
	// Transmission can fetch magnet metadata here, but a regular file cannot hold payload files.
	if err := os.MkdirAll(filepath.Dir(a.metadataPath), 0700); err != nil {
		return errMagnetDir
	}
	f, err := os.OpenFile(a.metadataPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		if f.Close() != nil {
			return errMagnetDir
		}
	} else if !errors.Is(err, fs.ErrExist) {
		return errMagnetDir
	}
	info, err := os.Lstat(a.metadataPath)
	if err != nil || !info.Mode().IsRegular() {
		return errMagnetDir
	}
	return nil
}

func (a *app) setDownloadRunning(ctx context.Context, hash string, start bool) error {
	if start {
		a.diskMu.Lock()
		defer a.diskMu.Unlock()
	}
	loadTasks := a.downloadTasks
	if start {
		loadTasks = a.diskDownloadTasks
	}
	tasks, err := loadTasks(ctx)
	if err != nil {
		return err
	}
	index := slices.IndexFunc(tasks, func(task downloadTask) bool { return strings.EqualFold(task.Hash, hash) })
	if index == -1 {
		return errTaskGone
	}
	task := tasks[index]
	args := map[string]any{"ids": []string{task.Hash}}
	if !start {
		if task.Directory == a.metadataPath {
			if err := a.setMetadataPaused(ctx, task, true); err != nil {
				return err
			}
		}
		return a.rpc.call(ctx, "torrent-stop", args, nil)
	}
	if task.Metadata < 1 {
		if err := a.prepareMetadataPath(ctx); err != nil {
			return err
		}
		if task.Directory != a.metadataPath {
			if task.Status != 0 {
				if err := a.rpc.call(ctx, "torrent-stop", args, nil); err != nil {
					return err
				}
				return errTaskBusy
			}
			if err := a.setDownloadDirectory(ctx, task.Hash, a.metadataPath); err != nil {
				return err
			}
		}
		if err := a.setMetadataPaused(ctx, task, false); err != nil {
			return err
		}
		return a.rpc.call(ctx, "torrent-start", args, nil)
	}
	if task.Remaining == nil {
		return errTaskSize
	}
	if task.Directory == a.metadataPath && task.Status != 0 {
		if err := a.rpc.call(ctx, "torrent-stop", args, nil); err != nil {
			return err
		}
		return errTaskBusy
	}

	if task.unallocated() > 0 {
		if err := a.checkDownloadSpace(tasks, task.Hash, task.unallocated()); err != nil {
			return err
		}
	}
	if task.Directory == a.metadataPath {
		if err := a.setMetadataPaused(ctx, task, false); err != nil {
			return err
		}
		if err := a.setDownloadDirectory(ctx, task.Hash, a.downloadDir); err != nil {
			return err
		}
	}
	return a.rpc.call(ctx, "torrent-start", args, nil)
}

func (a *app) setDownloadDirectory(ctx context.Context, hash, directory string) error {
	return a.rpc.call(ctx, "torrent-set-location", map[string]any{
		"ids": []string{hash}, "location": directory, "move": false,
	}, nil)
}

func (a *app) setMetadataPaused(ctx context.Context, task downloadTask, paused bool) error {
	if slices.Contains(task.Labels, metadataPaused) == paused {
		return nil
	}
	labels := slices.DeleteFunc(task.Labels, func(label string) bool { return label == metadataPaused })
	if paused {
		labels = append(labels, metadataPaused)
	}
	return a.rpc.call(ctx, "torrent-set", map[string]any{"ids": []string{task.Hash}, "labels": labels}, nil)
}

func (a *app) checkDownloadSpace(tasks []downloadTask, except string, needed uint64) error {
	space, err := downloadDiskSpace(a.downloadDir)
	if err != nil {
		return errDiskRead
	}
	if needed > a.assignableDiskSpace(space, tasks, except) {
		return errDiskFull
	}
	return nil
}

func (a *app) assignableDiskSpace(space diskSpace, tasks []downloadTask, except string) uint64 {
	available := space.Available - min(space.Available, min(space.Total/100, 1<<30))
	for _, reserved := range []uint64{a.archiveSpace, a.siteVideoSpace} {
		available -= min(available, reserved)
	}
	for _, task := range tasks {
		if task.Hash == except || task.Directory != a.downloadDir || task.Status == 0 || task.Metadata < 1 {
			continue
		}
		if task.Remaining == nil || task.unallocated() >= available {
			return 0
		}
		available -= task.unallocated()
	}
	return available
}

func (a *app) reserveArchiveSpace(ctx context.Context, needed uint64) error {
	a.diskMu.Lock()
	defer a.diskMu.Unlock()
	tasks, err := a.diskDownloadTasks(ctx)
	if err != nil {
		return errors.New("无法检查下载任务占用的磁盘空间")
	}
	if err := a.checkDownloadSpace(tasks, "", needed); err != nil {
		return err
	}
	a.archiveSpace = needed
	return nil
}

func (a *app) startReadyMagnets(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.admitReadyMagnets(ctx)
		}
	}
}

func (a *app) admitReadyMagnets(ctx context.Context) {
	a.taskDataMu.Lock()
	defer a.taskDataMu.Unlock()
	tasks, err := a.downloadTasks(ctx)
	if err != nil {
		return
	}
	for _, task := range tasks {
		if task.Directory != a.metadataPath || task.Metadata < 1 || slices.Contains(task.Labels, metadataPaused) {
			continue
		}
		if err := a.setDownloadRunning(ctx, task.Hash, true); err != nil && err != errDiskFull && err != errTaskBusy && ctx.Err() == nil {
			log.Printf("Start magnet %s: %v", task.Hash, err)
		}
	}
}
