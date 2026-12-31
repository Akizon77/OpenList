package emby

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

var episodeCodeRegexp = regexp.MustCompile(`(?i)\bS\d{1,2}E\d{1,2}\b`)

const (
	embyPageSize         = 1000
	embyItemFields       = "Path,Size,DateCreated,SeriesName,IndexNumber,ParentIndexNumber,MediaSources,MediaStreams"
	embyResumeFolderID   = "emby-resume"
	embyResumeFolderName = "继续观看"
	ResumePath           = "/" + embyResumeFolderName
)

func (d *Emby) getItems(ctx context.Context, parentID string) ([]embyItem, error) {
	_, userID := d.auth()
	query := url.Values{}
	query.Set("ParentId", parentID)
	query.Set("Recursive", "false")
	return d.getPagedItems(ctx, "/Users/"+userID+"/Items", query)
}

func (d *Emby) getResumeItems(ctx context.Context) ([]embyItem, error) {
	_, userID := d.auth()
	query := url.Values{}
	if rootID := strings.TrimSpace(d.RootFolderID); rootID != "" {
		query.Set("ParentId", rootID)
	}
	query.Set("Recursive", "true")
	query.Set("MediaTypes", "Video")
	query.Set("Fields", embyItemFields+",Type,SeriesId,SeasonId,UserData")
	query.Set("SortBy", "DatePlayed")
	query.Set("SortOrder", "Descending")
	items, err := d.getPagedItems(ctx, "/Users/"+userID+"/Items/Resume", query)
	if err != nil {
		return nil, err
	}
	for i := range items {
		it := &items[i]
		if it.IsFolder || it.ID == "" || (it.UserData.LastPlayedDate != "" && !it.needsSeasonDetail()) {
			continue
		}
		detail, detailErr := d.getItemDetail(ctx, it.ID)
		if detailErr != nil {
			continue
		}
		it.UserData.LastPlayedDate = cmp.Or(it.UserData.LastPlayedDate, detail.UserData.LastPlayedDate)
		it.Type = cmp.Or(it.Type, detail.Type)
		it.SeriesID = cmp.Or(it.SeriesID, detail.SeriesID)
		it.SeasonID = cmp.Or(it.SeasonID, detail.SeasonID)
		it.SeriesName = cmp.Or(strings.TrimSpace(it.SeriesName), detail.SeriesName)
		it.ParentIndex = cmp.Or(it.ParentIndex, detail.ParentIndex)
	}
	return items, nil
}

func (d *Emby) getPagedItems(ctx context.Context, endpoint string, query url.Values) ([]embyItem, error) {
	if query.Get("Fields") == "" {
		query.Set("Fields", embyItemFields)
	}
	items := make([]embyItem, 0)
	for startIndex := 0; ; {
		var page listResp
		query.Set("StartIndex", fmt.Sprintf("%d", startIndex))
		query.Set("Limit", fmt.Sprintf("%d", embyPageSize))
		if err := d.getJSON(ctx, endpoint, query, &page, "list"); err != nil {
			return nil, err
		}

		if page.TotalRecordCount == nil {
			return nil, fmt.Errorf("emby list response missing total record count at start index %d", startIndex)
		}
		totalRecordCount := *page.TotalRecordCount
		if totalRecordCount < 0 {
			return nil, fmt.Errorf("emby list response reported negative total record count %d", totalRecordCount)
		}
		if totalRecordCount < startIndex+len(page.Items) {
			return nil, fmt.Errorf("emby list response reported total record count %d below returned range ending at %d", totalRecordCount, startIndex+len(page.Items))
		}
		if len(page.Items) == 0 && startIndex < totalRecordCount {
			return nil, fmt.Errorf("emby list returned an empty page at start index %d before total count %d", startIndex, totalRecordCount)
		}
		items = append(items, page.Items...)
		startIndex += len(page.Items)
		if startIndex >= totalRecordCount || len(page.Items) == 0 {
			return items, nil
		}
	}
}
