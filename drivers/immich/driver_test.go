package immich

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
)

func TestSetThumbnailsHonorsShareBaseURL(t *testing.T) {
	d := &Immich{}
	d.MountPath = "/immich"

	objects := []*Object{
		{Object: model.Object{ID: "1", Name: "photo #1.jpg", Path: "/Album/photo #1.jpg"}, AssetType: "IMAGE"},
		{Object: model.Object{ID: "2", Name: "note.txt", Path: "/Album/note.txt"}, AssetType: "OTHER"},
	}
	ctx := context.WithValue(context.Background(), conf.ApiUrlKey, "https://files.example")
	ctx = context.WithValue(ctx, conf.ThumbnailBaseURLKey, &url.URL{
		Path:     "/sd/share123/Album",
		RawQuery: "type=thumb",
	})
	d.setThumbnails(ctx, objects, "share123/Album")

	want := "https://files.example/sd/share123/Album/photo%20%231.jpg?type=thumb"
	if got := objects[0].Thumbnail.Thumbnail; got != want {
		t.Fatalf("share thumbnail = %q, want %q", got, want)
	}
	if objects[1].Thumbnail.Thumbnail != "" {
		t.Fatalf("non-media thumbnail = %q, want empty", objects[1].Thumbnail.Thumbnail)
	}
}

func TestNamedObjectsDisambiguatesDuplicates(t *testing.T) {
	objects := []*Object{
		{Object: model.Object{ID: "a1", Name: "IMG.jpg"}},
		{Object: model.Object{ID: "a2", Name: "IMG.jpg"}},
	}
	got := namedObjects(objects, "/Album")
	if got[0].GetName() != "IMG [a1].jpg" || got[1].GetName() != "IMG [a2].jpg" {
		t.Fatalf("names = [%q, %q]", got[0].GetName(), got[1].GetName())
	}
}

func TestCopyRejectsUnsupportedTargetsWithoutFallbackError(t *testing.T) {
	d := &Immich{}
	asset := &Object{Object: model.Object{ID: "a1", Name: "photo.jpg"}, AlbumID: "album-1"}
	root := &Object{Object: model.Object{ID: rootID, Name: "root", IsFolder: true}}
	unassigned := &Object{Object: model.Object{ID: unassignedID, Name: unassignedName, IsFolder: true}}

	for _, target := range []model.Obj{root, unassigned} {
		err := d.Copy(context.Background(), asset, target)
		if err == nil {
			t.Fatalf("Copy to %s succeeded, want error", target.GetID())
		}
		if errors.Is(err, errs.NotSupport) {
			t.Fatalf("Copy to %s returned errs.NotSupport, which triggers download/upload fallback", target.GetID())
		}
		if !strings.Contains(err.Error(), "album") {
			t.Fatalf("unexpected error: %v", err)
		}
	}
}
