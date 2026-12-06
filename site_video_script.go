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
	playerVideoPattern  = regexp.MustCompile(`(?:^|,)\s*["']?(video_url|video_alt_url[0-9]*)(_(?:text|label|quality|height))?["']?\s*:\s*(?:"((?:[^"\\]|\\.)*)"|'((?:[^'\\]|\\.)*)'|([0-9]{3,4})\b)`)
	playerEscapePattern = regexp.MustCompile(`\\(?:[/\\"']|x[0-9A-Fa-f]{2}|u[0-9A-Fa-f]{4})`)
)

func scriptVideoLinks(scriptType string, script []byte) []pageVideoCandidate {
	if scriptType == "json-ld" {
		var document any
		if json.Unmarshal(script, &document) != nil {
			return nil
		}
		return videoObjectLinks(document, 0)
	}

	var primary, alternatives []pageVideoCandidate
	for _, start := range playerConfigPattern.FindAllIndex(script, 4) {
		config := playerConfigBody(script[start[1]:])
		fields := playerVideoPattern.FindAllSubmatch(config, 32)
		qualities := make(map[string]int)
		for _, field := range fields {
			if len(field[2]) != 0 {
				key := string(field[1])
				qualities[key] = max(qualities[key], videoQuality(string(field[3])+string(field[4])+string(field[5])))
			}
		}
		for _, field := range fields {
			if len(field[2]) != 0 {
				continue
			}
			value := field[3]
			if len(value) == 0 {
				value = field[4]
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
			key := string(field[1])
			candidate := pageVideoCandidate{link, qualities[key]}
			if key == "video_url" {
				primary = append(primary, candidate)
			} else {
				alternatives = append(alternatives, candidate)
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

func videoObjectLinks(node any, depth int) []pageVideoCandidate {
	if depth == 12 {
		return nil
	}
	var links []pageVideoCandidate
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
				var quality int
				switch height := node["height"].(type) {
				case string:
					quality = videoQuality(height)
				case float64:
					if height >= 144 && height <= 16384 {
						quality = int(height)
					}
				}
				links = append(links, pageVideoCandidate{link, quality})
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
