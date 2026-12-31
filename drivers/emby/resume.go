package emby

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
)

// Only direct children of the virtual resume folder carry this type. For a
// series, Object.ID identifies the season and currentID identifies the episode.
type resumeEntry struct {
	*model.Object
	currentID string
}

func IsResumeEntry(obj model.Obj) bool {
	_, ok := model.UnwrapObjName(obj).(*resumeEntry)
	return ok
}

func (*Emby) PreserveListOrder(dir string) bool {
	dir = path.Clean(dir)
	return dir == ResumePath || path.Dir(dir) == ResumePath
}

// Remove only hides the selected resume item for this Emby user. Never issue a
// media deletion, a played/unplayed update, or a playback position change.
func (d *Emby) Remove(ctx context.Context, obj model.Obj) error {
	entry, ok := obj.(*resumeEntry)
	if !ok || entry.currentID == "" {
		return errs.PermissionDenied
	}
	_, userID := d.auth()
	if userID == "" {
		return errs.PermissionDenied
	}
	endpoint := "/Users/" + url.PathEscape(userID) + "/Items/" + url.PathEscape(entry.currentID) + "/HideFromResume"
	if err := d.postJSONWithDevice(ctx, endpoint, url.Values{"Hide": {"true"}}, nil, nil, "hide from resume", embyDeviceID); err != nil {
		return fmt.Errorf("Emby failed to hide the selected resume item")
	}
	op.Cache.DeleteDirectoryTree(d, ResumePath)
	return nil
}

type currentEpisode struct{ *model.Object }

func (*currentEpisode) IsResumeCurrent() bool { return true }

func (it embyItem) isEpisode() bool {
	return strings.EqualFold(it.Type, "Episode") || (it.Type == "" && (it.SeasonID != "" || it.SeriesID != "" || it.SeriesName != "" && it.IndexNumber != nil))
}

func (it embyItem) needsSeasonDetail() bool {
	return it.isEpisode() && (it.SeasonID == "" || it.SeriesID == "" || strings.TrimSpace(it.SeriesName) == "" || it.ParentIndex == nil)
}

func (d *Emby) resumeEntries(ctx context.Context, includeFiles bool) ([]embyItem, error) {
	items, err := d.getResumeItems(ctx)
	if err != nil {
		return nil, err
	}
	// A season's SeriesId may only appear on a later page or on an episode
	// we will skip because another season of the same series came first.
	seriesBySeason := make(map[string]string)
	for i := range items {
		it := &items[i]
		it.ID = strings.TrimSpace(it.ID)
		if it.ID != "" && !it.IsFolder && it.SeasonID != "" && it.SeriesID != "" && it.isEpisode() {
			seriesBySeason[it.SeasonID] = it.SeriesID
		}
	}

	// Resume order is authoritative, including next episodes without a played date.
	seenSeries := make(map[string]bool)
	seenSeasons := make(map[string]bool)
	canLookup := true
	entries := make([]embyItem, 0, len(items))
	for _, it := range items {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if it.IsFolder || it.ID == "" {
			continue
		}
		if !it.isEpisode() {
			entries = append(entries, it)
			continue
		}
		if it.SeriesID == "" {
			it.SeriesID = seriesBySeason[it.SeasonID]
		}
		if seenSeries[it.SeriesID] {
			continue
		}
		if canLookup && it.needsSeasonDetail() && !seenSeasons[it.SeasonID] {
			canLookup = d.fillResumeSeason(ctx, &it)
		}
		// Some servers omit SeriesId on individual rows. Remember both IDs
		// so a later row with a known series cannot duplicate the same season.
		duplicate := seenSeries[it.SeriesID] || seenSeasons[it.SeasonID]
		if it.SeriesID != "" {
			seenSeries[it.SeriesID] = true
		}
		if it.SeasonID != "" {
			seenSeasons[it.SeasonID] = true
		}
		if duplicate {
			continue
		}
		if it.SeasonID != "" && strings.TrimSpace(it.SeriesName) != "" && it.ParentIndex != nil {
			it = embyItem{
				ID: it.SeasonID, Name: fmt.Sprintf("%s 第%d季", strings.TrimSpace(it.SeriesName), *it.ParentIndex),
				IsFolder: true, UserData: it.UserData, DateCreated: it.DateCreated, resumeEpisodeID: it.ID,
			}
		}
		entries = append(entries, it)
	}
	if includeFiles && canLookup {
		d.fillResumeFiles(ctx, entries)
	}
	return entries, ctx.Err()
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
