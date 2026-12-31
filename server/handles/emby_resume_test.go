package handles

import (
	"encoding/json"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
)

type resumeMarker struct{ *model.Object }

func (*resumeMarker) IsResumeCurrent() bool { return true }

func TestResumeFlagIsOptionalListMetadata(t *testing.T) {
	op.Cache.SetSetting(conf.SignAll, &model.SettingItem{Key: conf.SignAll, Value: "false"})
	t.Cleanup(op.Cache.ClearAll)
	objs := []model.Obj{&model.Object{Name: "E02.mkv"}, &resumeMarker{&model.Object{Name: "E03.mkv"}}}
	model.WrapObjsName(objs)
	data, err := json.Marshal(toObjsResp(objs, "/继续观看/Show", false))
	if err != nil {
		t.Fatal(err)
	}
	var rows []map[string]any
	if err = json.Unmarshal(data, &rows); err != nil {
		t.Fatal(err)
	}
	if _, exists := rows[0]["is_resume_current"]; exists || rows[1]["is_resume_current"] != true || rows[1]["name"] != "E03.mkv" {
		t.Fatalf("unexpected list metadata: %s", data)
	}
}
