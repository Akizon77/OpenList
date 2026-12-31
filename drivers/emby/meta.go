package emby

import (
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/keepalive"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
)

type KeepaliveSettings = keepalive.Config

type Addition struct {
	KeepaliveSettings
	driver.RootID
	URL        string `json:"url" required:"true"`
	ApiKey     string `json:"api_key"`
	UserID     string `json:"user_id"`
	Username   string `json:"username"`
	Password   string `json:"password"`
	LinkMethod string `json:"link_method" type:"select" options:"stream,download" default:"stream"`
}

var config = driver.Config{
	Name:            "Emby",
	NoLinkURL:       true,
	OnlyProxy:       true,
	NativeProxyOnly: true,
	LocalSort:       true,
	NoUpload:        true,
	DefaultRoot:     "",
	CheckStatus:     true,
}

func init() {
	op.RegisterDriver(func() driver.Driver {
		return &Emby{}
	})
}
