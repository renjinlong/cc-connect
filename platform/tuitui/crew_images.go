package tuitui

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"

	"github.com/chenhg5/cc-connect/core"
)

const maxCrewImages = 8

var errCrewImage = errors.New("could not load inbound image")

func crewImageURLs(data tuituiData) []string {
	if len(data.Images) > 0 {
		return data.Images
	}
	if data.File.URL == "" {
		return nil
	}
	// Use only attachments delivered by the platform, never links in chat text.
	switch strings.ToLower(filepath.Ext(data.File.Name)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp":
		return []string{data.File.URL}
	}
	if data.MsgType == "image" {
		return []string{data.File.URL}
	}
	return nil
}

func (p *Platform) fetchCrewImages(ctx context.Context, urls []string) ([]core.ImageAttachment, error) {
	if len(urls) > maxCrewImages {
		return nil, errCrewImage
	}
	images := make([]core.ImageAttachment, 0, len(urls))
	total := 0
	for i, raw := range urls {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" || u.User != nil || u.Scheme != "https" && u.Scheme != "http" {
			return nil, errCrewImage
		}
		buf, _, _, err := p.downloadAttachment(ctx, raw)
		if err != nil {
			return nil, errCrewImage
		}
		switch mime := http.DetectContentType(buf); mime {
		case "image/png", "image/jpeg", "image/gif", "image/webp":
			total += len(buf)
			if total > maxAttachmentBytes {
				return nil, errCrewImage
			}
			images = append(images, core.ImageAttachment{MimeType: mime, Data: buf, FileName: fmt.Sprintf("image_%d%s", i+1, core.ExtFromMime(mime))})
		default:
			return nil, errCrewImage
		}
	}
	return images, nil
}
