package emby

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
)

// The real season ID is also the ParentId for listing and searching.
// Keep playback state out of names so that changing episodes preserves paths.
type resumeSeason struct {
	*model.Object
	currentID string
}

type currentEpisode struct{ *model.Object }

func (*currentEpisode) IsResumeCurrent() bool { return true }

func (it embyItem) isEpisode() bool {
	return strings.EqualFold(it.Type, "Episode") || (it.Type == "" && (it.SeasonID != "" || it.SeriesID != "" || it.SeriesName != "" && it.IndexNumber != nil))
}

func (it embyItem) needsSeasonDetail() bool {
	return it.isEpisode() && (it.SeasonID == "" || it.SeriesID == "" || strings.TrimSpace(it.SeriesName) == "" || it.ParentIndex == nil)
}

func (d *Emby) resumeEntries(ctx context.Context) ([]embyItem, error) {
	items, err := d.getResumeItems(ctx)
	if err != nil {
		return nil, err
	}
	// A detail lookup can fill in dates the resume endpoint did not sort correctly.
	slices.SortStableFunc(items, func(a, b embyItem) int {
		first, _ := time.Parse(time.RFC3339Nano, a.UserData.LastPlayedDate)
		second, _ := time.Parse(time.RFC3339Nano, b.UserData.LastPlayedDate)
		return second.Compare(first)
	})
	seen := make(map[string]bool)
	entries := make([]embyItem, 0, len(items))
	for _, it := range items {
		if it.IsFolder || it.ID == "" {
			continue
		}
		if !it.isEpisode() {
			entries = append(entries, it)
			continue
		}
		// Some servers omit SeriesId even on detail requests. Only merge
		// known seasons in that case, never unrelated series with the same title.
		key := "series:" + it.SeriesID
		if it.SeriesID == "" {
			key = "season:" + it.SeasonID
		}
		if it.SeriesID != "" || it.SeasonID != "" {
			if seen[key] {
				continue
			}
			seen[key] = true
		}
		if it.SeasonID != "" && strings.TrimSpace(it.SeriesName) != "" && it.ParentIndex != nil {
			it = embyItem{
				ID: it.SeasonID, Name: fmt.Sprintf("%s 第%d季", strings.TrimSpace(it.SeriesName), *it.ParentIndex),
				IsFolder: true, UserData: it.UserData, DateCreated: it.DateCreated, resumeEpisodeID: it.ID,
			}
		}
		entries = append(entries, it)
	}
	return entries, nil
}

func sortSeason(items []embyItem) {
	slices.SortStableFunc(items, func(a, b embyItem) int {
		if a.IndexNumber == nil && b.IndexNumber == nil {
			return 0
		}
		if a.IndexNumber == nil {
			return 1
		}
		if b.IndexNumber == nil {
			return -1
		}
		return cmp.Compare(*a.IndexNumber, *b.IndexNumber)
	})
}
