package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	archiveFolder   = "解压"
	maxArchiveList  = 8 << 20
	maxArchiveItems = 10000
)

type archiveJob struct {
	destination string
	running     bool
	message     string
	cancel      context.CancelFunc
	done        chan struct{}
}

type archiveResult struct {
	State     string          `json:"state"`
	Directory string          `json:"directory,omitempty"`
	Files     []extractedFile `json:"files,omitempty"`
	Error     string          `json:"error,omitempty"`
}

type extractedFile struct {
	Name          string `json:"name"`
	Size          int64  `json:"size"`
	Directory     bool   `json:"directory,omitempty"`
	Preview       bool   `json:"preview,omitempty"`
	DirectPreview bool   `json:"directPreview,omitempty"`
}

func findArchiveTool() string {
	if runtime.GOOS == "linux" {
		if tool, err := exec.LookPath("/usr/local/lib/cloud-bt/7zz"); err == nil {
			return tool
		}
	}
	if tool := findMediaTool("7z"); tool != "" {
		return tool
	}
	return findMediaTool("7zz")
}

func archiveExtension(name string) bool {
	extension := strings.ToLower(path.Ext(name))
	return extension == ".zip" || extension == ".rar"
}

func archiveDestination(hash string, index int, name string) string {
	base := path.Base(name)
	stem := strings.TrimSuffix(base, path.Ext(base))
	if stem == "" || stem == "." || stem == ".." {
		stem = "archive"
	}
	return filepath.Join(taskArchiveDirectory(hash), strconv.Itoa(index), stem)
}

func taskArchiveDirectory(hash string) string {
	return filepath.Join(archiveFolder, strings.ToLower(hash))
}

func (a *app) archiveFile(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		a.taskDataMu.Lock()
		defer a.taskDataMu.Unlock()
	}
	file, info, name := a.openCompletedFile(w, r)
	if file == nil {
		return
	}
	defer func() {
		if file != nil {
			file.Close()
		}
	}()
	if !archiveExtension(name) || info.Size() == 0 {
		apiError(w, http.StatusUnsupportedMediaType, "请选择已下载完成的 ZIP 或 RAR 文件")
		return
	}
	index, _ := strconv.Atoi(r.PathValue("index"))
	destination := archiveDestination(r.PathValue("hash"), index, name)
	a.archiveMu.Lock()
	job := a.archiveJob
	if job.running && job.destination == destination {
		a.archiveMu.Unlock()
		writeJSON(w, http.StatusOK, archiveResult{State: "running"})
		return
	}
	result, err := a.downloadRoot.OpenRoot(destination)
	if err == nil {
		a.archiveMu.Unlock()
		defer result.Close()
		files, err := listExtractedFiles(result)
		if err != nil {
			apiError(w, http.StatusInternalServerError, "无法读取解压结果")
			return
		}
		writeJSON(w, http.StatusOK, archiveResult{State: "done", Directory: filepath.ToSlash(destination), Files: files})
		return
	}
	if !errors.Is(err, fs.ErrNotExist) {
		a.archiveMu.Unlock()
		apiError(w, http.StatusConflict, "解压目录不可用")
		return
	}
	if r.Method != http.MethodPost {
		a.archiveMu.Unlock()
		if job.destination == destination && job.message != "" {
			writeJSON(w, http.StatusOK, archiveResult{State: "failed", Error: job.message})
		} else {
			writeJSON(w, http.StatusOK, archiveResult{State: "idle"})
		}
		return
	}
	if a.archiveTool == "" {
		a.archiveMu.Unlock()
		apiError(w, http.StatusServiceUnavailable, "服务器需要安装 7-Zip，请运行 Cloud BT 的全组件更新")
		return
	}
	if job.running {
		a.archiveMu.Unlock()
		apiError(w, http.StatusConflict, "服务器正在解压另一个文件，请稍后重试")
		return
	}
	if a.archiveCtx.Err() != nil {
		a.archiveMu.Unlock()
		apiError(w, http.StatusServiceUnavailable, "服务正在停止")
		return
	}
	ctx, cancel := context.WithTimeout(a.archiveCtx, 2*time.Hour)
	job = archiveJob{destination: destination, running: true, cancel: cancel, done: make(chan struct{})}
	a.archiveJob = job
	a.archiveWG.Add(1)
	go a.runArchiveJob(ctx, file, name, job)
	file = nil
	a.archiveMu.Unlock()
	writeJSON(w, http.StatusAccepted, archiveResult{State: "running"})
}

func listExtractedFiles(root *os.Root) ([]extractedFile, error) {
	files := []extractedFile{}
	err := fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || name == "." || (!entry.IsDir() && !entry.Type().IsRegular()) {
			return err
		}
		if len(files) >= maxArchiveItems {
			return errors.New("too many extracted files")
		}
		if entry.IsDir() {
			files = append(files, extractedFile{Name: name, Directory: true})
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		preview, direct := videoPreviewOptions(name, info.Size())
		files = append(files, extractedFile{Name: name, Size: info.Size(), Preview: preview, DirectPreview: direct})
		return nil
	})
	return files, err
}

func (a *app) downloadArchiveFile(w http.ResponseWriter, r *http.Request) {
	file, info, name := a.openExtractedFile(w, r)
	if file == nil {
		return
	}
	defer file.Close()
	serveAttachment(w, r, file, info, path.Base(name))
}

func (a *app) previewArchiveFile(w http.ResponseWriter, r *http.Request) {
	file, info, name := a.openExtractedFile(w, r)
	if file == nil {
		return
	}
	defer file.Close()
	a.serveVideo(w, r, file, info, name)
}

func (a *app) openExtractedFile(w http.ResponseWriter, r *http.Request) (*os.File, os.FileInfo, string) {
	archive, _, name := a.openCompletedFile(w, r)
	if archive == nil {
		return nil, nil, ""
	}
	archive.Close()
	member := r.URL.Query().Get("path")
	localName, err := filepath.Localize(member)
	if err != nil || localName == "." || !archiveExtension(name) {
		apiError(w, http.StatusBadRequest, "无效的解压文件路径")
		return nil, nil, ""
	}
	index, _ := strconv.Atoi(r.PathValue("index"))
	result, err := a.downloadRoot.OpenRoot(archiveDestination(r.PathValue("hash"), index, name))
	if err != nil {
		apiError(w, http.StatusNotFound, "解压结果不存在")
		return nil, nil, ""
	}
	defer result.Close()
	info, err := result.Lstat(localName)
	if err != nil || !info.Mode().IsRegular() {
		apiError(w, http.StatusNotFound, "解压文件不存在")
		return nil, nil, ""
	}
	file, err := result.Open(localName)
	if err != nil {
		apiError(w, http.StatusNotFound, "解压文件不存在")
		return nil, nil, ""
	}
	info, err = file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		file.Close()
		apiError(w, http.StatusNotFound, "解压文件不存在")
		return nil, nil, ""
	}
	return file, info, member
}

func (a *app) runArchiveJob(ctx context.Context, file *os.File, name string, job archiveJob) {
	defer a.archiveWG.Done()
	defer job.cancel()
	err := a.extractArchive(ctx, file, name, job.destination)
	file.Close()
	a.archiveMu.Lock()
	a.archiveJob.running = false
	if err != nil {
		a.archiveJob.message = err.Error()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			a.archiveJob.message = "解压超时"
		}
	}
	close(job.done)
	a.archiveMu.Unlock()
	if err != nil && !errors.Is(ctx.Err(), context.Canceled) {
		log.Printf("Extract archive: %v", err)
	}
}

type archiveMember struct {
	original  string
	local     string
	size      int64
	directory bool
}

func (a *app) extractArchive(ctx context.Context, file *os.File, name, destination string) error {
	format := "-tzip"
	if strings.EqualFold(path.Ext(name), ".rar") {
		var signature [8]byte
		if _, err := file.ReadAt(signature[:], 0); err != nil || !bytes.Equal(signature[:6], []byte("Rar!\x1a\x07")) {
			return errors.New("无法识别 RAR 文件")
		}
		format = "-trar"
		if signature[6] == 1 {
			format = "-trar5"
		}
	}

	source := "/proc/self/fd/3"
	if runtime.GOOS != "linux" {
		dir, err := os.MkdirTemp("", "cloud-bt-archive-")
		if err != nil {
			return errors.New("无法创建解压临时目录")
		}
		defer os.RemoveAll(dir)
		source = filepath.Join(dir, path.Base(name))
		copyFile, err := os.OpenFile(source, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return errors.New("无法创建压缩包副本")
		}
		stopCopy := context.AfterFunc(ctx, func() { file.Close() })
		_, copyErr := io.Copy(copyFile, file)
		stopCopy()
		if err := errors.Join(copyErr, copyFile.Close()); err != nil {
			return errors.New("无法读取压缩包")
		}
	}
	password := "-p" + rand.Text()
	command := func(args ...string) *exec.Cmd {
		args = append(args, format, password, "--", source)
		cmd := exec.CommandContext(ctx, a.archiveTool, args...)
		if runtime.GOOS == "linux" {
			cmd.ExtraFiles = []*os.File{file}
		}
		return cmd
	}
	members, err := readArchiveMembers(command("l", "-slt", "-ba", "-sccUTF-8", "-spd"))
	if err != nil {
		return err
	}
	var needed uint64
	for _, member := range members {
		if uint64(member.size) > ^uint64(0)-needed {
			return errors.New("磁盘空间不足，无法解压")
		}
		needed += uint64(member.size)
	}
	if err := a.reserveArchiveSpace(ctx, needed); err != nil {
		return err
	}
	defer func() {
		a.diskMu.Lock()
		a.archiveSpace = 0
		a.diskMu.Unlock()
	}()

	parent := filepath.Dir(destination)
	if err := a.downloadRoot.MkdirAll(parent, 0750); err != nil {
		return errors.New("无法创建解压目录")
	}
	stage := filepath.Join(parent, ".extract-"+rand.Text())
	if err := a.downloadRoot.Mkdir(stage, 0700); err != nil {
		return errors.New("无法创建解压临时目录")
	}
	defer a.downloadRoot.RemoveAll(stage)
	output, err := a.downloadRoot.OpenRoot(stage)
	if err != nil {
		return errors.New("无法打开解压临时目录")
	}
	// 7-Zip only writes to stdout. Go validates the destination of each file.
	extractErr := writeArchiveMembers(ctx, output, members, command)
	closeErr := output.Close()
	if extractErr != nil {
		return extractErr
	}
	if closeErr != nil || a.downloadRoot.Rename(stage, destination) != nil {
		return errors.New("无法保存解压结果")
	}
	return nil
}

func readArchiveMembers(cmd *exec.Cmd) ([]archiveMember, error) {
	stdout, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return nil, errors.New("无法启动 7-Zip")
	}
	data, readErr := io.ReadAll(io.LimitReader(stdout, maxArchiveList+1))
	if readErr != nil || len(data) > maxArchiveList {
		cmd.Process.Kill()
		cmd.Wait()
		return nil, errors.New("无法读取压缩包目录或目录过大")
	}
	if cmd.Wait() != nil {
		return nil, errors.New("无法读取压缩包，文件可能已损坏或需要密码")
	}
	return parseArchiveMembers(string(data))
}

func parseArchiveMembers(list string) ([]archiveMember, error) {
	var members []archiveMember
	seen := make(map[string]bool)
	records := strings.Split(strings.ReplaceAll(list, "\r\n", "\n"), "\n\n")
	for _, record := range records {
		if strings.TrimSpace(record) == "" {
			continue
		}
		if len(seen) >= maxArchiveItems {
			return nil, errors.New("压缩包内的文件过多")
		}
		fields := make(map[string]string)
		for _, line := range strings.Split(record, "\n") {
			key, value, ok := strings.Cut(line, " = ")
			if ok {
				if _, present := fields[key]; present {
					return nil, errors.New("压缩包目录格式不受支持")
				}
				fields[key] = value
			}
		}
		original := fields["Path"]
		relative := strings.ReplaceAll(original, "\\", "/")
		local, err := filepath.Localize(relative)
		if err != nil || local == "." || strings.Contains(relative, ":") ||
			strings.IndexFunc(relative, unicode.IsControl) != -1 || seen[local] {
			return nil, errors.New("压缩包含有不安全或重复的路径")
		}
		seen[local] = true
		if fields["Encrypted"] == "+" {
			return nil, errors.New("在线解压暂不支持带密码的压缩包")
		}
		if fields["Split Before"] == "+" || fields["Split After"] == "+" {
			return nil, errors.New("在线解压暂不支持分卷压缩包")
		}
		if fields["Folder"] == "+" || strings.HasPrefix(fields["Attributes"], "D") {
			members = append(members, archiveMember{local: local, directory: true})
			continue
		}
		if fields["Symbolic Link"] != "" || fields["Hard Link"] != "" || fields["Copy Link"] != "" ||
			fields["Alternate Stream"] == "+" || strings.Contains(fields["Attributes"], " lrw") {
			return nil, errors.New("压缩包含有链接或其他特殊文件")
		}
		size, err := strconv.ParseInt(fields["Size"], 10, 64)
		if err != nil || size < 0 || size == 1<<63-1 {
			return nil, errors.New("无法读取解压后的文件大小")
		}
		members = append(members, archiveMember{original: original, local: local, size: size})
	}
	if len(members) == 0 {
		return nil, errors.New("压缩包内没有可解压的文件")
	}
	return members, nil
}

func writeArchiveMembers(ctx context.Context, root *os.Root, members []archiveMember, command func(...string) *exec.Cmd) error {
	for _, member := range members {
		if err := ctx.Err(); err != nil {
			return err
		}
		if member.directory {
			if err := root.MkdirAll(member.local, 0750); err != nil {
				return errors.New("无法创建解压子目录")
			}
			continue
		}
		cmd := command("x", "-so", "-spd", "-ssc", "-bso0", "-bsp0", "-i!"+member.original)
		if err := extractArchiveMember(root, member, cmd); err != nil {
			return err
		}
	}
	return nil
}

func extractArchiveMember(root *os.Root, member archiveMember, cmd *exec.Cmd) error {
	if err := root.MkdirAll(filepath.Dir(member.local), 0750); err != nil {
		return errors.New("无法创建解压子目录")
	}
	file, err := root.OpenFile(member.local, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return errors.New("无法创建解压文件")
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		file.Close()
		return errors.New("无法启动 7-Zip")
	}
	size, copyErr := io.Copy(file, io.LimitReader(stdout, member.size+1))
	if copyErr != nil || size > member.size {
		cmd.Process.Kill()
	}
	waitErr := cmd.Wait()
	if err := errors.Join(copyErr, file.Close(), waitErr); err != nil || size != member.size {
		return fmt.Errorf("无法解压 %q，文件可能已损坏或磁盘空间不足", member.original)
	}
	return nil
}
