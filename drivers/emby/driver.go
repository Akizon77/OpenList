package emby

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/keepalive"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
)

type Emby struct {
	model.Storage
	Addition

	client *http.Client
	token  string
	userID string
	authMu sync.Mutex
}

// Override saved policies on every load, including mounts created before mandatory proxying.
func (d *Emby) SetStorage(storage model.Storage) {
	storage.Proxy = model.Proxy{WebProxy: true, WebdavPolicy: "native_proxy"}
	d.Storage = storage
	d.KeepaliveSettings = keepalive.DefaultConfig()
}

func (d *Emby) Config() driver.Config {
	return config
}

func (d *Emby) GetAddition() driver.Additional {
	return &d.Addition
}

func (d *Emby) Init(ctx context.Context) (initErr error) {
	defer func() {
		keepalive.Default.Attach(d.ID, d.MountPath, d.RootFolderID, d.KeepaliveSettings, d, initErr != nil)
	}()
	d.URL = strings.TrimRight(strings.TrimSpace(d.URL), "/")
	if d.URL == "" {
		return fmt.Errorf("url is required")
	}

	d.client = base.HttpClient
	d.setAuth(strings.TrimSpace(d.ApiKey), strings.TrimSpace(d.UserID))
	token, userID := d.auth()

	if token != "" {
		if userID == "" {
			return fmt.Errorf("user_id is required when api_key is set")
		}
		op.MustSaveDriverStorage(d)
		return nil
	}

	if strings.TrimSpace(d.Username) == "" {
		return fmt.Errorf("please provide api_key+user_id or username(+password)")
	}

	if err := d.login(ctx); err != nil {
		return err
	}

	op.MustSaveDriverStorage(d)
	return nil
}

func (d *Emby) Drop(ctx context.Context) error {
	keepalive.Default.Detach(d.ID)
	return nil
}

func (d *Emby) List(ctx context.Context, dir model.Obj, args model.ListArgs) ([]model.Obj, error) {
	parentID := strings.TrimSpace(d.RootFolderID)
	if dir != nil && strings.TrimSpace(dir.GetID()) != "" {
		parentID = strings.TrimSpace(dir.GetID())
	}

	var (
		currentID string
		items     []embyItem
		err       error
	)
	switch parentID {
	case embyResumeFolderID:
		items, err = d.resumeEntries(ctx, true)
	case "":
		items, err = d.getViews(ctx)
	default:
		items, err = d.getItems(ctx, parentID)
		if season, ok := dir.(*resumeEntry); ok {
			currentID = season.currentID
			sortSeason(items)
		}
	}
	if err != nil {
		return nil, err
	}

	parentPath := "/"
	if dir != nil && strings.TrimSpace(dir.GetPath()) != "" {
		parentPath = dir.GetPath()
	}

	objs := make([]model.Obj, 0, len(items)+1)
	if parentPath == "/" && parentID == strings.TrimSpace(d.RootFolderID) {
		objs = append(objs, &model.Object{
			ID:       embyResumeFolderID,
			Name:     embyResumeFolderName,
			Path:     path.Join(parentPath, embyResumeFolderName),
			Modified: d.Modified,
			IsFolder: true,
		})
	}
	for _, it := range items {
		modified, parseErr := time.Parse(time.RFC3339Nano, it.DateCreated)
		if parentID == embyResumeFolderID {
			if played, err := time.Parse(time.RFC3339Nano, it.UserData.LastPlayedDate); err == nil && !played.IsZero() {
				modified = played
			}
		} else if parseErr != nil && currentID == "" {
			modified = time.Now()
		}

		id := strings.TrimSpace(it.ID)
		displayName := formatItemDisplayName(it)
		obj := &model.Object{
			ID:       id,
			Name:     displayName,
			Path:     path.Join(parentPath, displayName),
			Size:     embyItemSize(it),
			Modified: modified,
			IsFolder: it.IsFolder,
		}
		if it.IsFolder {
			obj.Size = 0
			if parentID == embyResumeFolderID {
				// A refreshed resume list can outlive a stale season listing after
				// playback on another device. Rebuild that listing on next access.
				op.Cache.DeleteDirectory(d, path.Join(parentPath, utils.MappingName(displayName)))
				objs = append(objs, &resumeEntry{Object: obj, currentID: it.resumeEpisodeID})
				continue
			}
		}
		if parentID == embyResumeFolderID {
			objs = append(objs, &resumeEntry{Object: obj, currentID: id})
		} else if currentID != "" && id == currentID && !it.IsFolder {
			objs = append(objs, &currentEpisode{obj})
		} else {
			objs = append(objs, obj)
		}
		objs = append(objs, d.sidecarObjects(it, parentPath, displayName, modified)...)
	}
	return objs, nil
}

func formatItemDisplayName(it embyItem) string {
	name := strings.TrimSpace(it.Name)
	id := strings.TrimSpace(it.ID)
	if name == "" || id == "" {
		return name
	}
	if it.IsFolder {
		return fmt.Sprintf("%s (ID%s)", name, id)
	}

	ext := embyItemExtension(it)
	base := name
	if nameExt := path.Ext(name); strings.EqualFold(nameExt, ext) || strings.EqualFold(nameExt, ".strm") {
		base = strings.TrimSpace(strings.TrimSuffix(name, nameExt))
	}

	episodeCode := ""
	if m := episodeCodeRegexp.FindString(base); m != "" {
		episodeCode = strings.ToUpper(m)
	} else if it.ParentIndex != nil && it.IndexNumber != nil && *it.ParentIndex > 0 && *it.IndexNumber > 0 {
		episodeCode = fmt.Sprintf("S%02dE%02d", *it.ParentIndex, *it.IndexNumber)
	}

	title := strings.TrimSpace(base)
	if episodeCode != "" {
		title = strings.TrimSpace(episodeCodeRegexp.ReplaceAllString(title, ""))
		title = strings.TrimSpace(strings.Trim(title, "-_:[]() "))
	}

	series := strings.TrimSpace(it.SeriesName)
	if series == "" && episodeCode != "" {
		if before, after, ok := strings.Cut(title, " - "); ok && before != "" {
			series = strings.TrimSpace(before)
			title = strings.TrimSpace(after)
		}
	}

	core := title
	if series != "" {
		if title == "" || strings.EqualFold(series, title) {
			core = series
		} else {
			core = series + " " + title
		}
	}
	if core == "" {
		core = base
	}
	if episodeCode != "" {
		core = fmt.Sprintf("%s - [%s]", core, episodeCode)
	}
	if ext == "" {
		return fmt.Sprintf("%s (ID%s)", core, id)
	}
	return fmt.Sprintf("%s (ID%s)%s", core, id, ext)
}

func (d *Emby) Link(ctx context.Context, file model.Obj, args model.LinkArgs) (*model.Link, error) {
	if args.Redirect {
		return nil, fmt.Errorf("Emby requires server proxying")
	}
	if ref, ok := decodeSidecarRef(file.GetID()); ok {
		sidecarURL, err := d.sidecarURL(ref)
		if err != nil {
			return nil, err
		}
		return &model.Link{
			URL:                    sidecarURL,
			Header:                 embyProxyHeaders(embyDeviceID),
			PrivateURL:             true,
			RequestHeaderAllowlist: embyProxyRequestHeaders,
		}, nil
	}
	if file.IsDir() {
		return nil, errs.NotFile
	}
	fileID := strings.TrimSpace(file.GetID())
	if fileID == "" {
		return nil, fmt.Errorf("invalid file id")
	}

	var (
		linkURL string
		err     error
	)
	if strings.EqualFold(strings.TrimSpace(d.LinkMethod), "download") {
		linkURL, err = d.buildAuthenticatedURL(path.Join("/Items", fileID, "Download"), nil)
	} else {
		detail, detailErr := d.getItemDetail(ctx, fileID)
		if detailErr != nil {
			return nil, detailErr
		}

		var streamPath string
		switch strings.ToLower(strings.TrimSpace(detail.MediaType)) {
		case "video":
			streamPath = "Videos"
		case "audio":
			streamPath = "Audio"
		default:
			return nil, fmt.Errorf("streaming is only supported for video and audio items")
		}

		mediaSourceID, mediaContainer := selectMediaSource(detail.MediaSources)
		endpoint := path.Join("/", streamPath, fileID, "stream")
		if mediaContainer != "" {
			endpoint += "." + mediaContainer
		}
		query := url.Values{"Static": {"true"}}
		if mediaSourceID != "" {
			query.Set("MediaSourceId", mediaSourceID)
		}
		linkURL, err = d.buildAuthenticatedURL(endpoint, query)
	}
	if err != nil {
		return nil, err
	}

	return &model.Link{
		URL:                    linkURL,
		Header:                 embyProxyHeaders(embyDeviceID),
		PrivateURL:             true,
		RequestHeaderAllowlist: embyProxyRequestHeaders,
	}, nil
}

var _ driver.Driver = (*Emby)(nil)
