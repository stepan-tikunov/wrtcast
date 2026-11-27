package extsubs

import (
	"bufio"
	"bytes"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var (
	timingLine = regexp.MustCompile(`^\s*((?:\d+:)?\d{1,2}:\d{2}[.,]\d{1,3})\s+-->\s+((?:\d+:)?\d{1,2}:\d{2}[.,]\d{1,3})`)
	// ASS override tags ({\an8}) and font tags, which WebVTT has none of.
	dropTags = regexp.MustCompile(`\{\\[^}]*\}|</?font[^>]*>`)
)

// toVTT is an SRT (or WebVTT) file as WebVTT, its times run at scale: each
// cue's index left out, its lines and italics kept.
func toVTT(data []byte, scale float64) []byte {
	var out bytes.Buffer
	out.WriteString("WEBVTT\n\n")
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	var cue []string
	flush := func() {
		if len(cue) > 1 {
			for _, line := range cue {
				out.WriteString(line)
				out.WriteByte('\n')
			}
			out.WriteByte('\n')
		}
		cue = nil
	}
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r ")
		if match := timingLine.FindStringSubmatch(line); match != nil {
			flush()
			start, okStart := seconds(match[1])
			end, okEnd := seconds(match[2])
			if !okStart || !okEnd {
				continue
			}
			cue = []string{stamp(start*scale) + " --> " + stamp(end*scale)}
			continue
		}
		if strings.TrimSpace(line) == "" {
			flush()
			continue
		}
		if cue == nil {
			// An index, or a WebVTT header or note.
			continue
		}
		if text := strings.TrimSpace(dropTags.ReplaceAllString(line, "")); text != "" {
			cue = append(cue, text)
		}
	}
	flush()
	return out.Bytes()
}

func seconds(value string) (float64, bool) {
	parts := strings.Split(strings.ReplaceAll(value, ",", "."), ":")
	total := 0.0
	for _, part := range parts {
		number, err := strconv.ParseFloat(part, 64)
		if err != nil {
			return 0, false
		}
		total = total*60 + number
	}
	return total, true
}

func stamp(value float64) string {
	millis := int64(value*1000 + 0.5)
	return fmt.Sprintf("%02d:%02d:%02d.%03d", millis/3600000, millis/60000%60, millis/1000%60, millis%1000)
}
