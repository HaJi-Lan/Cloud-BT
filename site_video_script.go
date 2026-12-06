package main

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

var (
	playerConfigPattern = regexp.MustCompile(`\bflashvars\s*=\s*\{`)
	playerObjectTokens  = regexp.MustCompile(`(?s)"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'|/\*.*?\*/|//[^\r\n]*|[{}]`)
	playerVideoPattern  = regexp.MustCompile(`(?:^|,)\s*["']?(video_url|video_alt_url[0-9]*)["']?\s*:\s*(?:"((?:[^"\\]|\\.)*)"|'((?:[^'\\]|\\.)*)')`)
	playerEscapePattern = regexp.MustCompile(`\\(?:[/\\"']|x[0-9A-Fa-f]{2}|u[0-9A-Fa-f]{4})`)
)

func scriptVideoLinks(scriptType string, script []byte) []string {
	if scriptType == "json-ld" {
		var document any
		if json.Unmarshal(script, &document) != nil {
			return nil
		}
		return videoObjectLinks(document, 0)
	}

	var primary, alternatives []string
	for _, start := range playerConfigPattern.FindAllIndex(script, 4) {
		config := playerConfigBody(script[start[1]:])
		for _, field := range playerVideoPattern.FindAllSubmatch(config, 16) {
			value := field[2]
			if len(value) == 0 {
				value = field[3]
			}
			if len(value) == 0 || len(value) > 4096 {
				continue
			}
			link := playerEscapePattern.ReplaceAllStringFunc(string(value), func(escape string) string {
				if len(escape) == 2 {
					return escape[1:]
				}
				number, _ := strconv.ParseUint(escape[2:], 16, 16)
				if utf8.ValidRune(rune(number)) {
					return string(rune(number))
				}
				return escape
			})
			link = strings.ReplaceAll(link, "&amp;", "&")
			if string(field[1]) == "video_url" {
				primary = append(primary, link)
			} else {
				alternatives = append(alternatives, link)
			}
		}
	}
	return append(primary, alternatives...)
}

func playerConfigBody(script []byte) []byte {
	script = script[:min(len(script), 64<<10)]
	depth := 1
	for _, token := range playerObjectTokens.FindAllIndex(script, -1) {
		switch script[token[0]] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return script[:token[0]]
			}
		}
	}
	return nil
}

func videoObjectLinks(node any, depth int) []string {
	if depth == 12 {
		return nil
	}
	var links []string
	switch node := node.(type) {
	case []any:
		for _, child := range node {
			links = append(links, videoObjectLinks(child, depth+1)...)
			if len(links) >= 16 {
				break
			}
		}
	case map[string]any:
		if schemaVideoObject(node["@type"]) {
			if link, ok := node["contentUrl"].(string); ok && link != "" {
				links = append(links, link)
			}
		}
		for _, key := range []string{"@graph", "mainEntity", "video"} {
			if child, ok := node[key]; ok {
				links = append(links, videoObjectLinks(child, depth+1)...)
			}
		}
	}
	return links[:min(16, len(links))]
}

func schemaVideoObject(value any) bool {
	switch value := value.(type) {
	case string:
		return value == "VideoObject" || value == "https://schema.org/VideoObject" || value == "http://schema.org/VideoObject"
	case []any:
		for _, item := range value {
			if name, ok := item.(string); ok && schemaVideoObject(name) {
				return true
			}
		}
	}
	return false
}
