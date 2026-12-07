package danmaku

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestSelectMatchPrefersExactTitleAndEpisode(t *testing.T) {
	candidates := []AnimeCandidate{
		{
			AnimeID:    1,
			AnimeTitle: "Series",
			Type:       "tvseries",
			Episodes: []EpisodeCandidate{
				{EpisodeID: 101, EpisodeTitle: "第1话"},
				{EpisodeID: 102, EpisodeTitle: "第2话"},
			},
		},
		{
			AnimeID:    2,
			AnimeTitle: "Series Movie",
			Type:       "movie",
			Episodes: []EpisodeCandidate{
				{EpisodeID: 201, EpisodeTitle: "Movie"},
			},
		},
	}
	status, match, episodeID := selectMatch(candidates, "Series", false, intPointerValue(1), intPointerValue(2))
	if status != MatchStatusMatched || match == nil || episodeID != 102 || match.AnimeID != 1 {
		t.Fatalf("status=%q match=%#v episodeID=%d", status, match, episodeID)
	}
}

func TestSelectMatchReturnsAmbiguousForMultipleExactCandidates(t *testing.T) {
	candidates := []AnimeCandidate{
		{AnimeID: 1, AnimeTitle: "Series", Episodes: []EpisodeCandidate{{EpisodeID: 101, EpisodeTitle: "第1话"}}},
		{AnimeID: 2, AnimeTitle: "Series", Episodes: []EpisodeCandidate{{EpisodeID: 201, EpisodeTitle: "第1话"}}},
	}
	status, match, _ := selectMatch(candidates, "Series", false, intPointerValue(1), intPointerValue(1))
	if status != MatchStatusAmbiguous || match != nil {
		t.Fatalf("status=%q match=%#v", status, match)
	}
}

func TestSelectMatchSupportsSpecials(t *testing.T) {
	candidates := []AnimeCandidate{{
		AnimeID:    1,
		AnimeTitle: "Series",
		Episodes: []EpisodeCandidate{
			{EpisodeID: 101, EpisodeTitle: "第1话"},
			{EpisodeID: 191, EpisodeTitle: "S1 Special"},
			{EpisodeID: 192, EpisodeTitle: "S2 OVA"},
		},
	}}
	status, match, episodeID := selectMatch(candidates, "Series", false, intPointerValue(0), intPointerValue(2))
	if status != MatchStatusMatched || match == nil || episodeID != 192 {
		t.Fatalf("status=%q match=%#v episodeID=%d", status, match, episodeID)
	}
}

func TestServiceSearchFallsBackToOriginalTitle(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query().Get("anime")
		animes := []any{}
		if query == "Original Title" {
			animes = []any{map[string]any{
				"animeId":    9,
				"animeTitle": "Original Title",
				"type":       "tvseries",
				"episodes": []any{
					map[string]any{"episodeId": 901, "episodeTitle": "第1话"},
				},
			}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "animes": animes})
	}))
	defer server.Close()

	service := NewService(newTestClient(t, server))
	result, err := service.Search(context.Background(), SearchInput{
		Media: &MediaMetadata{
			ItemType:      "Episode",
			Name:          "Episode One",
			SeriesName:    "Primary Title",
			OriginalTitle: "Original Title",
			SeasonNumber:  intPointerValue(1),
			EpisodeNumber: intPointerValue(1),
		},
	})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if result.Query != "Original Title" || result.Status != MatchStatusMatched || result.EpisodeID != 901 {
		t.Fatalf("result = %#v", result)
	}
	if len(result.FallbackQueries) != 1 || result.FallbackQueries[0] != "Original Title" {
		t.Fatalf("fallback queries = %#v", result.FallbackQueries)
	}
}

func TestServiceSearchFallsBackWhenPrimaryCandidatesDoNotMatchEpisode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query().Get("anime")
		var animes []any
		switch query {
		case "Primary Title":
			animes = []any{map[string]any{
				"animeId":    1,
				"animeTitle": "Primary Title",
				"type":       "tvseries",
				"episodes": []any{
					map[string]any{"episodeId": 101, "episodeTitle": "第1话"},
				},
			}}
		case "Original Title":
			animes = []any{map[string]any{
				"animeId":    9,
				"animeTitle": "Original Title",
				"type":       "tvseries",
				"episodes": []any{
					map[string]any{"episodeId": 902, "episodeTitle": "第2话"},
				},
			}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "animes": animes})
	}))
	defer server.Close()

	service := NewService(newTestClient(t, server))
	result, err := service.Search(context.Background(), SearchInput{
		Media: &MediaMetadata{
			ItemType:      "Episode",
			SeriesName:    "Primary Title",
			OriginalTitle: "Original Title",
			SeasonNumber:  intPointerValue(1),
			EpisodeNumber: intPointerValue(2),
		},
	})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if result.Query != "Original Title" || result.Status != MatchStatusMatched || result.EpisodeID != 902 {
		t.Fatalf("result = %#v", result)
	}
}

func TestServiceSearchManualQueryOverridesStructuredEpisode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("anime"); got != "Manual Title" {
			t.Fatalf("anime query = %q", got)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"animes": []any{map[string]any{
				"animeId":    3,
				"animeTitle": "Manual Title Season 2",
				"type":       "tvseries",
				"episodes": []any{
					map[string]any{"episodeId": 301, "episodeTitle": "第1话"},
					map[string]any{"episodeId": 302, "episodeTitle": "第2话"},
					map[string]any{"episodeId": 303, "episodeTitle": "第3话"},
				},
			}},
		})
	}))
	defer server.Close()

	service := NewService(newTestClient(t, server))
	result, err := service.Search(context.Background(), SearchInput{
		Query: "Manual Title S02E03",
		Media: &MediaMetadata{
			ItemType:      "Episode",
			SeriesName:    "Wrong Title",
			SeasonNumber:  intPointerValue(1),
			EpisodeNumber: intPointerValue(1),
		},
	})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if result.Status != MatchStatusMatched || result.EpisodeID != 303 || result.SeasonNumber == nil || *result.SeasonNumber != 2 {
		t.Fatalf("result = %#v", result)
	}
}

func TestServiceSearchFansubPrefixFrierenInSingleRequest(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if got := r.URL.Query().Get("anime"); got != "葬送的芙莉莲" {
			t.Fatalf("anime query = %q, want 葬送的芙莉莲", got)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"animes": []any{map[string]any{
				"animeId":    10,
				"animeTitle": "葬送的芙莉莲",
				"type":       "tvseries",
				"episodes": []any{
					map[string]any{"episodeId": 1004, "episodeTitle": "第4话 魂之眠地"},
					map[string]any{"episodeId": 1005, "episodeTitle": "第5话 死者的幻影"},
				},
			}},
		})
	}))
	defer server.Close()

	service := NewService(newTestClient(t, server))
	result, err := service.Search(context.Background(), SearchInput{
		Path: "/番剧/[S01E05][北宇治字幕组] 葬送的芙莉莲 - 死者的幻影.mp4",
		Media: &MediaMetadata{
			Name:       "[S01E05][北宇治字幕组] 葬送的芙莉莲 - 死者的幻影.mp4",
			ParentName: "番剧",
		},
	})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if requests.Load() != 1 {
		t.Fatalf("requests = %d, want 1", requests.Load())
	}
	if result.Status != MatchStatusMatched || result.EpisodeID != 1005 {
		t.Fatalf("result = %#v", result)
	}
	if result.SuggestedQuery != "葬送的芙莉莲 S01E05" {
		t.Fatalf("suggested_query = %q, want 葬送的芙莉莲 S01E05", result.SuggestedQuery)
	}
}

func TestServiceSearchPrefersArcTitleOverBaseSeries(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("anime"); got != "刀剑神域" {
			t.Fatalf("anime query = %q, want 刀剑神域", got)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"animes": []any{
				map[string]any{
					"animeId":    1,
					"animeTitle": "刀剑神域",
					"type":       "tvseries",
					"episodes": []any{
						map[string]any{"episodeId": 105, "episodeTitle": "第5话"},
					},
				},
				map[string]any{
					"animeId":    2,
					"animeTitle": "刀剑神域 爱丽丝篇",
					"type":       "tvseries",
					"episodes": []any{
						map[string]any{"episodeId": 205, "episodeTitle": "第5话"},
					},
				},
			},
		})
	}))
	defer server.Close()

	service := NewService(newTestClient(t, server))
	result, err := service.Search(context.Background(), SearchInput{
		Media: &MediaMetadata{
			Name: "[S01E05][字幕组] 刀剑神域 - 爱丽丝篇.mp4",
		},
	})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if result.Status != MatchStatusMatched || result.Match == nil || result.Match.AnimeID != 2 || result.EpisodeID != 205 {
		t.Fatalf("result = %#v", result)
	}
}

func TestServiceSearchFallsBackAcrossBilingualTitles(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query().Get("anime")
		var animes []any
		if query == "Sousou no Frieren" {
			animes = []any{map[string]any{
				"animeId":    11,
				"animeTitle": "Sousou no Frieren",
				"type":       "tvseries",
				"episodes": []any{
					map[string]any{"episodeId": 1105, "episodeTitle": "EP05"},
				},
			}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "animes": animes})
	}))
	defer server.Close()

	service := NewService(newTestClient(t, server))
	result, err := service.Search(context.Background(), SearchInput{
		Media: &MediaMetadata{
			Name: "[Lilith-Raws] 葬送的芙莉莲 ／ Sousou no Frieren - 05 [Baha][WEB-DL][1080p].mp4",
		},
	})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if result.Status != MatchStatusMatched || result.EpisodeID != 1105 || result.Query != "Sousou no Frieren" {
		t.Fatalf("result = %#v", result)
	}
	if result.SuggestedQuery != "Sousou no Frieren" {
		t.Fatalf("suggested_query = %q, want Sousou no Frieren", result.SuggestedQuery)
	}
}

func TestServiceSearchMultiLevelPathAndEpisodeTitleOnlyFallback(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query().Get("anime")
		var animes []any
		if query == "葬送的芙莉莲" {
			animes = []any{map[string]any{
				"animeId":    12,
				"animeTitle": "葬送的芙莉莲",
				"type":       "tvseries",
				"episodes": []any{
					map[string]any{"episodeId": 1205, "episodeTitle": "第5话 死者的幻影"},
				},
			}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "animes": animes})
	}))
	defer server.Close()

	service := NewService(newTestClient(t, server))

	t.Run("three level season path", func(t *testing.T) {
		result, err := service.Search(context.Background(), SearchInput{
			Path: "/Anime/葬送的芙莉莲/Season 1/05.mkv",
			Media: &MediaMetadata{
				Name:       "05.mkv",
				ParentName: "Season 1",
			},
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if result.Status != MatchStatusMatched || result.EpisodeID != 1205 || result.SuggestedQuery != "葬送的芙莉莲 S01E05" {
			t.Fatalf("result = %#v", result)
		}
	})

	t.Run("episode title only file falls back to parent series", func(t *testing.T) {
		result, err := service.Search(context.Background(), SearchInput{
			Path: "/番剧/葬送的芙莉莲/[S01E05][北宇治字幕组] 死者的幻影.mp4",
			Media: &MediaMetadata{
				Name:       "[S01E05][北宇治字幕组] 死者的幻影.mp4",
				ParentName: "葬送的芙莉莲",
			},
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if result.Status != MatchStatusMatched || result.EpisodeID != 1205 || result.SuggestedQuery != "葬送的芙莉莲 S01E05" {
			t.Fatalf("result = %#v", result)
		}
	})
}

func TestServiceSearchMatchesByEpisodeTitleWithoutNumberAndStrippedYearFallback(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query().Get("anime")
		var animes []any
		switch query {
		case "葬送的芙莉莲":
			animes = []any{map[string]any{
				"animeId":    13,
				"animeTitle": "葬送的芙莉莲",
				"type":       "tvseries",
				"episodes": []any{
					map[string]any{"episodeId": 1304, "episodeTitle": "第4话 魂之眠地"},
					map[string]any{"episodeId": 1305, "episodeTitle": "第5话 死者的幻影"},
				},
			}}
		case "Movie":
			animes = []any{map[string]any{
				"animeId":    20,
				"animeTitle": "Movie",
				"type":       "movie",
				"episodes": []any{
					map[string]any{"episodeId": 2001, "episodeTitle": "Movie"},
				},
			}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "animes": animes})
	}))
	defer server.Close()

	service := NewService(newTestClient(t, server))

	epResult, err := service.Search(context.Background(), SearchInput{
		Media: &MediaMetadata{
			Name: "葬送的芙莉莲 - 死者的幻影.mp4",
		},
	})
	if err != nil {
		t.Fatalf("Search() episode title error = %v", err)
	}
	if epResult.Status != MatchStatusMatched || epResult.EpisodeID != 1305 {
		t.Fatalf("epResult = %#v", epResult)
	}

	movieResult, err := service.Search(context.Background(), SearchInput{
		Media: &MediaMetadata{
			Name: "Movie.2024.2160p.mkv",
		},
	})
	if err != nil {
		t.Fatalf("Search() movie fallback error = %v", err)
	}
	if movieResult.Status != MatchStatusMatched || movieResult.EpisodeID != 2001 || movieResult.Query != "Movie" {
		t.Fatalf("movieResult = %#v", movieResult)
	}
}
