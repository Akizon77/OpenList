package emby

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

const resumeBatchSize = 50

// Optional lookups must not retry a throttled request or trigger re-login
// for every row. The main Resume request uses the normal client policy.
func (d *Emby) resumeLookup(ctx context.Context, id, fields string, ids []string, out any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	token, userID := d.auth()
	endpoint := "/Users/" + url.PathEscape(userID) + "/Items"
	query := url.Values{"Fields": {fields}, "EnableImages": {"false"}, "EnableUserData": {"true"}}
	if id != "" {
		endpoint += "/" + url.PathEscape(id)
	} else {
		query.Set("Ids", strings.Join(ids, ","))
		query.Set("Limit", strconv.Itoa(len(ids)))
	}
	return d.doJSONRequest(ctx, http.MethodGet, endpoint, query, nil, token, out, "resume lookup", embyDeviceID, 1)
}

// Limit fallback to unsupported queries and individual missing items.
// Transport, authentication and server failures stop all remaining lookups.
func resumeLookupUnsupported(err error) bool {
	var e *embyHTTPError
	if !errors.As(err, &e) {
		return false
	}
	switch e.statusCode {
	case http.StatusOK, http.StatusBadRequest, http.StatusNotFound, http.StatusMethodNotAllowed,
		http.StatusRequestURITooLong, http.StatusUnprocessableEntity, http.StatusNotImplemented:
		return true
	}
	return false
}

func (d *Emby) fillResumeSeason(ctx context.Context, it *embyItem) bool {
	var detail embyItem
	if err := d.resumeLookup(ctx, it.ID, embyResumeFields, nil, &detail); err != nil {
		return resumeLookupUnsupported(err)
	}
	if detail.ID == "" || detail.ID == it.ID {
		it.SeriesID = cmp.Or(it.SeriesID, detail.SeriesID)
		it.SeasonID = cmp.Or(it.SeasonID, detail.SeasonID)
		it.SeriesName = cmp.Or(strings.TrimSpace(it.SeriesName), detail.SeriesName)
		it.ParentIndex = cmp.Or(it.ParentIndex, detail.ParentIndex)
		it.IndexNumber = cmp.Or(it.IndexNumber, detail.IndexNumber)
		it.mergeResumeMedia(detail)
	}
	return true
}

func (it *embyItem) mergeResumeMedia(detail embyItem) {
	if len(detail.MediaSources) > 0 {
		it.MediaSources = detail.MediaSources
	}
	it.Path = cmp.Or(it.Path, detail.Path)
	it.Size = cmp.Or(it.Size, detail.Size)
	it.DateCreated = cmp.Or(it.DateCreated, detail.DateCreated)
	it.UserData.LastPlayedDate = cmp.Or(it.UserData.LastPlayedDate, detail.UserData.LastPlayedDate)
}

func (d *Emby) fillResumeFiles(ctx context.Context, entries []embyItem) {
	byID := make(map[string][]*embyItem)
	var ids []string
	for i := range entries {
		it := &entries[i]
		if it.IsFolder || len(it.MediaSources) > 0 {
			continue
		}
		if _, ok := byID[it.ID]; !ok {
			ids = append(ids, it.ID)
		}
		byID[it.ID] = append(byID[it.ID], it)
	}

	batchSupported := true
	for batch := range slices.Chunk(ids, resumeBatchSize) {
		if batchSupported {
			var result listResp
			if err := d.resumeLookup(ctx, "", embyItemFields, batch, &result); err != nil {
				if !resumeLookupUnsupported(err) {
					return
				}
				batchSupported = false
			} else {
				for _, detail := range result.Items {
					for _, it := range byID[detail.ID] {
						it.mergeResumeMedia(detail)
					}
				}
			}
		}
		for _, id := range batch {
			if len(byID[id][0].MediaSources) > 0 {
				continue
			}
			var detail embyItem
			if err := d.resumeLookup(ctx, id, embyItemFields, nil, &detail); err != nil {
				if !resumeLookupUnsupported(err) {
					return
				}
				continue
			}
			if detail.ID == "" || detail.ID == id {
				for _, it := range byID[id] {
					it.mergeResumeMedia(detail)
				}
			}
		}
	}
}
