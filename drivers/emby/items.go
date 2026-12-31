package emby

import (
	"context"
	"fmt"
	"net/url"
	"path"
	"strings"
)

func (d *Emby) getViews(ctx context.Context) ([]embyItem, error) {
	_, userID := d.auth()
	var data listResp
	if err := d.getJSON(ctx, "/Users/"+userID+"/Views", nil, &data, "views"); err != nil {
		return nil, err
	}
	if data.TotalRecordCount == nil {
		return nil, fmt.Errorf("emby views response missing total record count")
	}
	if *data.TotalRecordCount != len(data.Items) {
		return nil, fmt.Errorf("emby views response reported total record count %d but returned %d items", *data.TotalRecordCount, len(data.Items))
	}
	return data.Items, nil
}

func (d *Emby) getItemDetail(ctx context.Context, fileID string) (*embyItem, error) {
	_, userID := d.auth()
	var detail embyItem
	query := url.Values{}
	query.Set("Fields", "Type,SeriesId,SeasonId,SeriesName,OriginalTitle,ParentIndexNumber,IndexNumber,MediaSources,MediaType,RunTimeTicks,UserData")
	if err := d.getJSON(ctx, "/Users/"+userID+"/Items/"+fileID, query, &detail, "item detail"); err != nil {
		return nil, err
	}
	return &detail, nil
}

func embyItemExtension(item embyItem) string {
	candidates := make([]string, 0, len(item.MediaSources)*2+2)
	for _, source := range item.MediaSources {
		candidates = append(candidates, embyPathExtension(source.Path), embyContainerExtension(source.Container))
	}
	candidates = append(candidates, embyPathExtension(item.Path), path.Ext(strings.TrimSpace(item.Name)))

	fallback := ""
	for _, ext := range candidates {
		if ext == "" {
			continue
		}
		if fallback == "" {
			fallback = ext
		}
		if !strings.EqualFold(ext, ".strm") {
			return ext
		}
	}
	return fallback
}

func embyPathExtension(rawPath string) string {
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" {
		return ""
	}
	if parsed, err := url.Parse(rawPath); err == nil && parsed.Path != "" {
		if ext := path.Ext(parsed.Path); ext != "" {
			return ext
		}
	}
	if index := strings.IndexAny(rawPath, "?#"); index >= 0 {
		rawPath = rawPath[:index]
	}
	return path.Ext(rawPath)
}

func embyContainerExtension(container string) string {
	container = strings.TrimSpace(strings.SplitN(container, ",", 2)[0])
	container = strings.TrimPrefix(container, ".")
	if container == "" {
		return ""
	}
	return "." + container
}

const embyMinPlausibleStrmBytes = 64 * 1024

func hasStrmSuffix(raw string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(raw)), ".strm")
}

func isStrmOrRemoteSource(item embyItem, source *embyMediaSource) bool {
	if hasStrmSuffix(item.Path) || hasStrmSuffix(item.Name) {
		return true
	}
	if source == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(source.Protocol), "Http") {
		return true
	}
	srcPath := strings.ToLower(strings.TrimSpace(source.Path))
	return strings.HasSuffix(srcPath, ".strm") ||
		strings.HasPrefix(srcPath, "http://") ||
		strings.HasPrefix(srcPath, "https://")
}

func primaryMediaSource(mediaSources []embyMediaSource) *embyMediaSource {
	var fallback *embyMediaSource
	for i := range mediaSources {
		source := &mediaSources[i]
		if source.SupportsDirectStream {
			return source
		}
		if fallback == nil {
			fallback = source
		}
	}
	return fallback
}

// embyItemSize returns the display/metadata byte size for an Emby item.
// It prefers MediaSources[].Size over item.Size and suppresses the tiny
// .strm text-file length when a remote/STRM source has no real media size.
func embyItemSize(item embyItem) int64 {
	if item.IsFolder {
		return 0
	}
	if src := primaryMediaSource(item.MediaSources); src != nil {
		remoteOrStrm := isStrmOrRemoteSource(item, src)
		if src.Size > 0 {
			if !remoteOrStrm || src.Size >= embyMinPlausibleStrmBytes {
				return src.Size
			}
			return 0
		}
		if remoteOrStrm {
			return 0
		}
	} else if isStrmOrRemoteSource(item, nil) {
		return 0
	}
	if item.Size > 0 {
		return item.Size
	}
	return 0
}

func selectMediaSource(mediaSources []embyMediaSource) (string, string) {
	var fallback *embyMediaSource
	for i := range mediaSources {
		source := &mediaSources[i]
		if strings.TrimSpace(source.ID) == "" {
			continue
		}
		if source.SupportsDirectStream {
			return strings.TrimSpace(source.ID), strings.TrimSpace(source.Container)
		}
		if fallback == nil {
			fallback = source
		}
	}
	if fallback != nil {
		return strings.TrimSpace(fallback.ID), strings.TrimSpace(fallback.Container)
	}
	return "", ""
}
