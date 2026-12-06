package main

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	videoQualityLabel    = regexp.MustCompile(`(?i)\b([0-9]{3,5})\s*p\b`)
	videoDimensionsLabel = regexp.MustCompile(`(?i)\b([0-9]{3,5})\s*[x×]\s*([0-9]{3,5})\b`)
)

func videoQuality(label string) int {
	label = strings.TrimSpace(label)
	switch strings.ToLower(label) {
	case "8k":
		return 4320
	case "4k", "uhd":
		return 2160
	case "2k", "qhd":
		return 1440
	case "fhd", "full hd":
		return 1080
	case "hd":
		return 720
	}
	if match := videoDimensionsLabel.FindStringSubmatch(label); match != nil {
		width, _ := strconv.Atoi(match[1])
		height, _ := strconv.Atoi(match[2])
		label = strconv.Itoa(min(width, height))
	} else if match := videoQualityLabel.FindStringSubmatch(label); match != nil {
		label = match[1]
	}
	if pixels, err := strconv.Atoi(label); err == nil && pixels >= 144 && pixels <= 16384 {
		return pixels
	}
	return 0
}

func urlVideoQuality(target *url.URL) int {
	query := target.Query()
	for _, key := range []string{"height", "resolution", "quality", "res"} {
		if quality := videoQuality(query.Get(key)); quality > 0 {
			return quality
		}
	}
	return videoQuality(strings.ReplaceAll(target.Path, "_", "-"))
}

const maxVideoMetadata = 2 << 20

// Read MP4/MOV display dimensions from video tracks, skipping the media payload.
// If the movie atom is near the end, request its bytes through the same client.
func probeSiteVideoDimensions(ctx context.Context, client *http.Client, video *resolvedVideo) (int, int) {
	switch video.ext {
	case ".mkv", ".webm":
		return probeMatroskaDimensions(ctx, client, video)
	case ".mp4", ".mov", ".3gp":
	default:
		return 0, 0
	}
	prefix, _ := video.reader.Peek(512)
	if buffered := video.reader.Buffered(); buffered > len(prefix) {
		prefix, _ = video.reader.Peek(buffered)
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	length := video.response.ContentLength
	data, position := prefix, int64(0)
	for atoms, requests := 0, 0; atoms < 64; atoms++ {
		if len(data) < 16 && length > position+int64(len(data)) && requests < 4 {
			data = readVideoRange(ctx, client, video.response, position, min(int64(4096), length-position))
			requests++
		}
		kind, header, size := videoAtom(data)
		if header == 0 || (length > 0 && size > length-position) {
			return 0, 0
		}
		if kind == "moov" {
			if size > maxVideoMetadata {
				return 0, 0
			}
			if size > int64(len(data)) {
				data = readVideoRange(ctx, client, video.response, position, size)
			}
			if size <= int64(len(data)) {
				return movieTrackDimensions(data[header:size])
			}
			return 0, 0
		}
		position += size
		data = data[min(size, int64(len(data))):]
	}
	return 0, 0
}

func probeMatroskaDimensions(ctx context.Context, client *http.Client, video *resolvedVideo) (int, int) {
	prefix, _ := video.reader.Peek(video.reader.Buffered())
	if width, height := matroskaDimensions(prefix); width > 0 && height > 0 {
		return width, height
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	return matroskaDimensions(readVideoRange(ctx, client, video.response, 0, min(video.response.ContentLength, 128<<10)))
}

func matroskaDimensions(data []byte) (int, int) {
	segment := findEBMLElement(data, 0x18538067, true)
	tracks := findEBMLElement(segment, 0x1654AE6B, false)
	width, height := 0, 0
	for len(tracks) > 0 {
		id, body, rest := readEBMLElement(tracks, false)
		if id == 0 {
			break
		}
		tracks = rest
		if id != 0xAE || ebmlUint(findEBMLElement(body, 0x83, false)) != 1 {
			continue
		}
		video := findEBMLElement(body, 0xE0, false)
		w := ebmlUint(findEBMLElement(video, 0xB0, false))
		h := ebmlUint(findEBMLElement(video, 0xBA, false))
		if w > 0 && h > 0 && (min(w, h) > min(width, height) ||
			(min(w, h) == min(width, height) && max(w, h) > max(width, height))) {
			width, height = w, h
		}
	}
	return width, height
}

func findEBMLElement(data []byte, wanted uint64, allowPartial bool) []byte {
	for len(data) > 0 {
		id, body, rest := readEBMLElement(data, allowPartial)
		if id == 0 || id == wanted {
			return body
		}
		data = rest
	}
	return nil
}

func readEBMLElement(data []byte, allowPartial bool) (uint64, []byte, []byte) {
	id, idLength := ebmlVInt(data, false)
	size, sizeLength := ebmlVInt(data[idLength:], true)
	if idLength == 0 || idLength > 4 || sizeLength == 0 {
		return 0, nil, nil
	}
	data = data[idLength+sizeLength:]
	unknown := size == (uint64(1)<<(7*sizeLength))-1
	if unknown || size > uint64(len(data)) {
		if allowPartial {
			return id, data, nil
		}
		return 0, nil, nil
	}
	return id, data[:size], data[size:]
}

func ebmlVInt(data []byte, stripMarker bool) (uint64, int) {
	if len(data) == 0 || data[0] == 0 {
		return 0, 0
	}
	length, marker := 1, byte(0x80)
	for data[0]&marker == 0 {
		length++
		marker >>= 1
	}
	if length > len(data) {
		return 0, 0
	}
	value := uint64(data[0])
	if stripMarker {
		value &= uint64(marker - 1)
	}
	for _, digit := range data[1:length] {
		value = value<<8 | uint64(digit)
	}
	return value, length
}

func ebmlUint(data []byte) int {
	if len(data) > 2 {
		return 0
	}
	value := 0
	for _, digit := range data {
		value = value<<8 | int(digit)
	}
	return value
}

func readVideoRange(ctx context.Context, client *http.Client, full *http.Response, offset, size int64) []byte {
	if size <= 0 || full.ContentLength <= 0 || offset > full.ContentLength-size || !plainVideoEncoding(full) {
		return nil
	}
	req := full.Request.Clone(ctx)
	end := offset + size - 1
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, end))
	tag := strongVideoETag(full)
	if tag != "" {
		req.Header.Set("If-Range", tag)
	}
	response, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusPartialContent || response.Request.URL.String() != full.Request.URL.String() ||
		response.Header.Get("Content-Range") != fmt.Sprintf("bytes %d-%d/%d", offset, end, full.ContentLength) ||
		!plainVideoEncoding(response) || (tag != "" && response.Header.Get("ETag") != "" && tag != response.Header.Get("ETag")) {
		return nil
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(response.Body, data); err != nil {
		return nil
	}
	return data
}

func videoAtom(data []byte) (kind string, header, size int64) {
	if len(data) < 8 {
		return "", 0, 0
	}
	header, size = 8, int64(binary.BigEndian.Uint32(data))
	if size == 1 && len(data) >= 16 {
		header, size = 16, int64(binary.BigEndian.Uint64(data[8:]))
	}
	if size < header {
		return "", 0, 0
	}
	return string(data[4:8]), header, size
}

func findVideoAtom(data []byte, name string) []byte {
	for len(data) >= 8 {
		kind, header, size := videoAtom(data)
		if header == 0 || size > int64(len(data)) {
			break
		}
		if kind == name {
			return data[header:size]
		}
		data = data[size:]
	}
	return nil
}

func movieTrackDimensions(movie []byte) (int, int) {
	width, height := 0, 0
	for len(movie) >= 8 {
		kind, header, size := videoAtom(movie)
		if header == 0 || size > int64(len(movie)) {
			break
		}
		track := movie[header:size]
		movie = movie[size:]
		if kind != "trak" {
			continue
		}
		handler := findVideoAtom(findVideoAtom(track, "mdia"), "hdlr")
		dimensions := findVideoAtom(track, "tkhd")
		if len(handler) < 12 || string(handler[8:12]) != "vide" || len(dimensions) < 84 {
			continue
		}
		offset := 76
		if dimensions[0] == 1 {
			offset = 88
		}
		if len(dimensions) < offset+8 || dimensions[0] > 1 {
			continue
		}
		w := int(binary.BigEndian.Uint32(dimensions[offset:]) >> 16)
		h := int(binary.BigEndian.Uint32(dimensions[offset+4:]) >> 16)
		media := findVideoAtom(track, "mdia")
		table := findVideoAtom(findVideoAtom(media, "minf"), "stbl")
		entries := findVideoAtom(table, "stsd")
		if len(entries) >= 8 {
			// Visual sample entries store the encoded frame size independently
			// of any scaling applied by the track header.
			_, entryHeader, entrySize := videoAtom(entries[8:])
			if entryHeader != 0 && entrySize >= entryHeader+28 && entrySize <= int64(len(entries)-8) {
				entry := entries[8+entryHeader:]
				if sw, sh := binary.BigEndian.Uint16(entry[24:]), binary.BigEndian.Uint16(entry[26:]); sw > 0 && sh > 0 {
					w, h = int(sw), int(sh)
				}
			}
		}
		if h > 0 && w > 0 && (min(w, h) > min(width, height) ||
			(min(w, h) == min(width, height) && max(w, h) > max(width, height))) {
			width, height = w, h
		}
	}
	return width, height
}
