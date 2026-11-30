package driver

import (
	"context"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
)

// DriverSearchArgs describes a search scoped to a single storage mount.
// Parent is relative to the storage root ("/" for the mount root), and Page is 1-based.
type DriverSearchArgs struct {
	Parent   string
	Keywords string
	Scope    int // 0: all, 1: directories, 2: files
	Page     int
	PerPage  int
}

// Searcher is optionally implemented by drivers whose backend supports native search.
// Returned SearchNode.Parent paths must be relative to the storage root, and names
// should match directory listings so results can be opened directly.
type Searcher interface {
	Search(ctx context.Context, args DriverSearchArgs) ([]model.SearchNode, int64, error)
}
