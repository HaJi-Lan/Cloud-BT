package main

import "net/http"

type diskSpace struct {
	Available uint64 `json:"available"`
	Total     uint64 `json:"total"`
}

func (a *app) getDiskSpace(w http.ResponseWriter, r *http.Request) {
	space, err := downloadDiskSpace(a.downloadDir)
	if err != nil {
		apiError(w, http.StatusServiceUnavailable, "暂时无法读取下载盘空间")
		return
	}
	writeJSON(w, http.StatusOK, space)
}
