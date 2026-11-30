package db_non_full_text

import (
	"context"

	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/search/searcher"
)

func (D DB) Count(ctx context.Context) (int64, error) {
	return db.CountSearchNodes()
}

func (D DB) CountByPrefix(ctx context.Context, prefix string) (int64, error) {
	return db.CountSearchNodesByPrefix(prefix)
}

var _ searcher.Counter = (*DB)(nil)
