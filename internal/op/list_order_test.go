package op

import (
	"context"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
)

type listOrderDriver struct {
	listErrDriver
	preserve bool
}

func (d *listOrderDriver) Config() driver.Config             { return driver.Config{LocalSort: true} }
func (d *listOrderDriver) PreserveListOrder(dir string) bool { return d.preserve && dir == "/" }

func TestListOrderSurvivesCacheUpdates(t *testing.T) {
	for _, preserve := range []bool{true, false} {
		d := &listOrderDriver{preserve: preserve}
		d.storage = model.Storage{MountPath: "/" + t.Name(), CacheExpiration: 30, Sort: model.Sort{OrderBy: "name", ExtractFolder: "front"}}
		d.files = []model.Obj{&model.Object{Name: "Z"}, &model.Object{Name: "A"}, &model.Object{Name: "D", IsFolder: true}}
		list := func(want string) {
			t.Helper()
			files, err := List(context.Background(), d, "/", model.ListArgs{SkipHook: true})
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			for _, f := range files {
				got += f.GetName()
			}
			if got != want {
				t.Fatalf("preserve=%v order=%s, want %s", preserve, got, want)
			}
		}
		want := "DAZ"
		if preserve {
			want = "ZAD"
		}
		list(want)
		list(want)
		cached, ok := Cache.dirCache.Get(Key(d, "/"))
		if !ok {
			t.Fatal("directory not cached")
		}
		cached.UpdateObject("A", &model.Object{Name: "B"})
		want = "DBZ"
		if preserve {
			want = "ZBD"
		}
		list(want)
		cached.RemoveObject("B")
		if preserve {
			list("ZD")
		} else {
			list("DZ")
		}
		Cache.DeleteDirectoryTree(d, "/")
	}
}
