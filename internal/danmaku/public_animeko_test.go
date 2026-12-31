package danmaku

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func assertFullBrowserHeaders(t *testing.T, r *http.Request, expectBilibiliSite bool, wantAccept string) {
	t.Helper()
	if got := r.Header.Get("User-Agent"); got != browserUserAgent {
		t.Errorf("%s User-Agent = %q, want %q", r.URL.Path, got, browserUserAgent)
	}
	if strings.Contains(strings.ToLower(r.Header.Get("User-Agent")), "openlist") {
		t.Errorf("%s User-Agent leaked OpenList: %q", r.URL.Path, r.Header.Get("User-Agent"))
	}
	if wantAccept != "" {
		if got := r.Header.Get("Accept"); got != wantAccept {
			t.Errorf("%s Accept = %q, want %q", r.URL.Path, got, wantAccept)
		}
	}
	if got := r.Header.Get("Accept-Language"); got != browserAcceptLanguage {
		t.Errorf("%s Accept-Language = %q, want %q", r.URL.Path, got, browserAcceptLanguage)
	}
	if got := r.Header.Get("Sec-Ch-Ua"); got != browserSecChUA {
		t.Errorf("%s Sec-Ch-Ua = %q, want %q", r.URL.Path, got, browserSecChUA)
	}
	if got := r.Header.Get("Sec-Ch-Ua-Mobile"); got != browserSecChUAMobile {
		t.Errorf("%s Sec-Ch-Ua-Mobile = %q, want %q", r.URL.Path, got, browserSecChUAMobile)
	}
	if got := r.Header.Get("Sec-Ch-Ua-Platform"); got != browserSecChUAPlatform {
		t.Errorf("%s Sec-Ch-Ua-Platform = %q, want %q", r.URL.Path, got, browserSecChUAPlatform)
	}
	if got := r.Header.Get("Sec-Fetch-Dest"); got != "empty" {
		t.Errorf("%s Sec-Fetch-Dest = %q, want empty", r.URL.Path, got)
	}
	if got := r.Header.Get("Sec-Fetch-Mode"); got != "cors" {
		t.Errorf("%s Sec-Fetch-Mode = %q, want cors", r.URL.Path, got)
	}
	if expectBilibiliSite {
		if got := r.Header.Get("Sec-Fetch-Site"); got != "same-site" {
			t.Errorf("%s Sec-Fetch-Site = %q, want same-site", r.URL.Path, got)
		}
		if got := r.Header.Get("Referer"); got != "https://www.bilibili.com/" {
			t.Errorf("%s Referer = %q, want https://www.bilibili.com/", r.URL.Path, got)
		}
		if got := r.Header.Get("Origin"); got != "https://www.bilibili.com" {
			t.Errorf("%s Origin = %q, want https://www.bilibili.com", r.URL.Path, got)
		}
	} else {
		if got := r.Header.Get("Sec-Fetch-Site"); got != "cross-site" {
			t.Errorf("%s Sec-Fetch-Site = %q, want cross-site", r.URL.Path, got)
		}
		if got := r.Header.Get("Referer"); got != "" {
			t.Errorf("%s Referer = %q, want empty", r.URL.Path, got)
		}
		if got := r.Header.Get("Origin"); got != "" {
			t.Errorf("%s Origin = %q, want empty", r.URL.Path, got)
		}
	}
}

func TestPublicAnimekoMatchesNonBilibiliBangumiSharesIndexAndConvertsDanmaku(t *testing.T) {
	var bangumiDataCalls, animekoSubjectCalls, bgmEpisodesCalls, primaryDanmakuCalls, fallbackDanmakuCalls, dandanCalls atomic.Int32

	bangumiDataServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertFullBrowserHeaders(t, r, false, browserAcceptJSON)
		bangumiDataCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []any{
				map[string]any{
					"title": "生徒会にも穴はある！",
					"titleTranslate": map[string][]string{
						"zh-Hans": {"学生会也有洞！"},
						"zh-Hant": {"學生會也有洞！"},
					},
					"type": "tv",
					"sites": []any{
						map[string]any{"site": "bangumi", "id": "554779"},
						map[string]any{"site": "gamer", "id": "144986"},
					},
				},
			},
		})
	}))
	defer bangumiDataServer.Close()

	bgmAPIServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertFullBrowserHeaders(t, r, false, browserAcceptJSON)
		bgmEpisodesCalls.Add(1)
		http.Error(w, "api.bgm.tv should not be needed when Animeko /v2/subjects succeeds", http.StatusGatewayTimeout)
	}))
	defer bgmAPIServer.Close()

	animekoPrimary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertFullBrowserHeaders(t, r, false, browserAcceptJSON)
		if strings.HasPrefix(r.URL.Path, "/v1/danmaku/") {
			primaryDanmakuCalls.Add(1)
		}
		http.Error(w, "primary temporarily unavailable", http.StatusBadGateway)
	}))
	defer animekoPrimary.Close()

	animekoSecondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertFullBrowserHeaders(t, r, false, browserAcceptJSON)
		switch r.URL.Path {
		case "/v2/subjects/554779":
			animekoSubjectCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":     554779,
				"name":   "生徒会にも穴はある！",
				"nameCn": "学生会也有洞！",
				"episodes": []any{
					map[string]any{"episodeId": 1738535, "type": "MAIN", "sort": "1", "ep": "1", "name": "第1話", "nameCn": "第一话"},
					map[string]any{"episodeId": 1738540, "type": "MAIN", "sort": "6", "ep": "6", "name": "おわった／梅と先生／こまろのせかい", "nameCn": "玩完了／梅与老师／驹絽的世界"},
					map[string]any{"episodeId": 1738900, "type": "SPECIAL", "sort": "1", "ep": nil, "name": "SP1", "nameCn": "特别篇"},
					map[string]any{"episodeId": 1738999, "type": "OP", "sort": "1", "ep": nil, "name": "OP", "nameCn": ""},
				},
			})
		case "/v1/danmaku/1738540":
			fallbackDanmakuCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"danmakuList": []any{
					map[string]any{
						"id": "dm-2",
						"danmakuInfo": map[string]any{
							"playTime": 116842,
							"color":    -1,
							"text":     "魔",
							"location": "NORMAL",
						},
					},
					map[string]any{
						"id": "dm-1",
						"danmakuInfo": map[string]any{
							"playTime": 5250,
							"color":    -65536,
							"text":     "前排打卡",
							"location": "TOP",
						},
					},
					map[string]any{
						"id": "dm-2",
						"danmakuInfo": map[string]any{
							"playTime": 116842,
							"color":    -1,
							"text":     "重复弹幕应去重",
							"location": "NORMAL",
						},
					},
					map[string]any{
						"id": "dm-3",
						"danmakuInfo": map[string]any{
							"playTime": 200000,
							"color":    255,
							"text":     "底部字幕",
							"location": "BOTTOM",
						},
					},
					map[string]any{
						"id": "dm-4",
						"danmakuInfo": map[string]any{
							"playTime": 210000,
							"color":    0,
							"text":     "默认白色",
							"location": "NORMAL",
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer animekoSecondary.Close()

	dandanServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dandanCalls.Add(1)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}))
	defer dandanServer.Close()

	sharedStore := NewBangumiDataStore([]string{bangumiDataServer.URL + "/data.json"}, bangumiDataServer.Client())
	biliClient := NewBilibiliPublicClient(BilibiliPublicConfig{
		BangumiData:      sharedStore,
		DisablePGCSearch: true,
	}, bangumiDataServer.Client())
	animekoClient := NewAnimekoPublicClient(AnimekoPublicConfig{
		BangumiData:          sharedStore,
		BangumiAPIBaseURL:    bgmAPIServer.URL,
		DanmakuBaseURLs:      []string{animekoPrimary.URL, animekoSecondary.URL},
		DisableBangumiSearch: true,
	}, bgmAPIServer.Client())

	service := NewServiceWithConfig(ServiceConfig{
		PublicProvider:   biliClient,
		AnimekoProvider:  animekoClient,
		DandanplayClient: newTestClient(t, dandanServer),
		PublicFirst:      true,
	})

	input := SearchInput{
		Path: "/GDrive/ani/Bangumi/2026-10_学生会也有洞！/[S01E06][悠哈璃羽字幕社] 学生会也有洞！ - 玩完了|梅与老师|驹驹的世界.mp4",
		Media: &MediaMetadata{
			Name:       "[S01E06][悠哈璃羽字幕社] 学生会也有洞！ - 玩完了|梅与老师|驹驹的世界.mp4",
			ParentName: "2026-10_学生会也有洞！",
		},
	}

	res, err := service.Search(context.Background(), input)
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	wantEpisodeID := animekoEpisodeIDBase + 1738540
	if res.Status != MatchStatusMatched || res.EpisodeID != wantEpisodeID {
		t.Fatalf("Search() result = %#v, want matched episode %d", res, wantEpisodeID)
	}
	if res.Match == nil || res.Match.TypeDescription != "Animeko" || res.Match.AnimeTitle != "学生会也有洞！" {
		t.Fatalf("Match = %#v", res.Match)
	}
	if dandanCalls.Load() != 0 {
		t.Fatalf("dandanplay calls = %d, want 0 (Animeko should satisfy before broken fallback)", dandanCalls.Load())
	}
	if bangumiDataCalls.Load() != 1 {
		t.Fatalf("bangumi-data calls = %d, want 1 (shared across Bilibili and Animeko)", bangumiDataCalls.Load())
	}

	comments, err := service.Comments(context.Background(), res.EpisodeID)
	if err != nil {
		t.Fatalf("Comments() error = %v", err)
	}
	if comments.Count != 4 || len(comments.Comments) != 4 {
		t.Fatalf("comments = %#v, want 4 deduplicated comments", comments)
	}
	if comments.Comments[0].Text != "前排打卡" || comments.Comments[0].Time != 5.25 || comments.Comments[0].Mode != 1 || comments.Comments[0].Color != "#ff0000" {
		t.Fatalf("comment[0] = %#v", comments.Comments[0])
	}
	if comments.Comments[1].Text != "魔" || comments.Comments[1].Time != 116.842 || comments.Comments[1].Mode != 0 || comments.Comments[1].Color != "#ffffff" {
		t.Fatalf("comment[1] = %#v", comments.Comments[1])
	}
	if comments.Comments[2].Text != "底部字幕" || comments.Comments[2].Time != 200 || comments.Comments[2].Mode != 2 || comments.Comments[2].Color != "#0000ff" {
		t.Fatalf("comment[2] = %#v", comments.Comments[2])
	}
	if comments.Comments[3].Text != "默认白色" || comments.Comments[3].Color != "#ffffff" {
		t.Fatalf("comment[3] = %#v", comments.Comments[3])
	}
	if primaryDanmakuCalls.Load() != 1 || fallbackDanmakuCalls.Load() != 1 {
		t.Fatalf("danmaku node calls: primary=%d secondary=%d, want 1 and 1", primaryDanmakuCalls.Load(), fallbackDanmakuCalls.Load())
	}

	// SP episode resolution skips OP/ED (type >= 2) and matches SP1.
	spRes, err := service.Search(context.Background(), SearchInput{
		Path:  "/GDrive/ani/Bangumi/2026-10_学生会也有洞！/SP/SP01.mp4",
		Media: &MediaMetadata{Name: "SP01.mp4", ParentName: "SP"},
	})
	if err != nil {
		t.Fatalf("SP Search() error = %v", err)
	}
	if spRes.Status != MatchStatusMatched || spRes.EpisodeID != animekoEpisodeIDBase+1738900 {
		t.Fatalf("SP result = %#v", spRes)
	}
	if animekoSubjectCalls.Load() != 1 {
		t.Fatalf("animekoSubjectCalls = %d, want 1 (cached)", animekoSubjectCalls.Load())
	}
	if bgmEpisodesCalls.Load() != 0 {
		t.Fatalf("bgmEpisodesCalls = %d, want 0 (Animeko /v2/subjects avoids slow api.bgm.tv)", bgmEpisodesCalls.Load())
	}
}

func TestPublicAnimekoFallsBackToBangumiSubjectSearch(t *testing.T) {
	var searchCalls atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertFullBrowserHeaders(t, r, false, browserAcceptJSON)
		switch r.URL.Path {
		case "/data.json":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
		case "/v0/search/subjects":
			searchCalls.Add(1)
			if r.Method != http.MethodPost {
				t.Errorf("method = %s, want POST", r.Method)
			}
			if got := r.Header.Get("Content-Type"); got != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", got)
			}
			var body struct {
				Keyword string `json:"keyword"`
				Filter  struct {
					Type []int `json:"type"`
				} `json:"filter"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatalf("decode search body: %v", err)
			}
			if body.Keyword != "新作未入库番剧" || len(body.Filter.Type) != 1 || body.Filter.Type[0] != 2 {
				t.Errorf("unexpected search body: %+v", body)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []any{
					map[string]any{
						"id":       600001,
						"name":     "Original New Anime",
						"name_cn":  "新作未入库番剧",
						"platform": "TV",
					},
				},
			})
		case "/v0/episodes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total": 1,
				"data": []any{
					map[string]any{"id": 2000001, "type": 0, "sort": 3, "ep": 3, "name_cn": "第三话"},
				},
			})
		case "/v1/danmaku/2000001":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"danmakuList": []any{
					map[string]any{
						"id": "n1",
						"danmakuInfo": map[string]any{
							"playTime": 1000,
							"color":    16777215,
							"text":     "来自搜索兜底",
							"location": "NORMAL",
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	animekoClient := NewAnimekoPublicClient(AnimekoPublicConfig{
		BangumiDataURLs:   []string{server.URL + "/data.json"},
		BangumiAPIBaseURL: server.URL,
		DanmakuBaseURLs:   []string{server.URL},
	}, server.Client())

	service := NewServiceWithConfig(ServiceConfig{
		AnimekoProvider: animekoClient,
		PublicFirst:     true,
	})

	res, err := service.Search(context.Background(), SearchInput{
		Path:  "/Anime/新作未入库番剧/S01E03.mkv",
		Media: &MediaMetadata{Name: "S01E03.mkv", ParentName: "新作未入库番剧"},
	})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if res.Status != MatchStatusMatched || res.EpisodeID != animekoEpisodeIDBase+2000001 {
		t.Fatalf("res = %#v", res)
	}
	if searchCalls.Load() != 1 {
		t.Fatalf("searchCalls = %d, want 1", searchCalls.Load())
	}

	comments, err := service.Comments(context.Background(), res.EpisodeID)
	if err != nil {
		t.Fatalf("Comments() error = %v", err)
	}
	if comments.Count != 1 || comments.Comments[0].Text != "来自搜索兜底" {
		t.Fatalf("comments = %#v", comments)
	}
}

func TestBrowserHeadersAppliedAcrossBilibiliAndDandanplay(t *testing.T) {
	const sampleXML = `<?xml version="1.0" encoding="UTF-8"?><i><d p="1.0,1,25,16777215,1700000000,0,a,1">ok</d></i>`

	biliServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pgc/review/user":
			assertFullBrowserHeaders(t, r, true, browserAcceptJSON)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code":   0,
				"result": map[string]any{"media": map[string]any{"season_id": 100, "title": "测试番", "type_name": "番剧"}},
			})
		case "/pgc/web/season/section":
			assertFullBrowserHeaders(t, r, true, browserAcceptJSON)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"result": map[string]any{
					"main_section": map[string]any{
						"episodes": []any{map[string]any{"cid": 12345, "title": "1"}},
					},
				},
			})
		case "/12345.xml":
			assertFullBrowserHeaders(t, r, true, browserAcceptXML)
			_, _ = w.Write(compressRawDeflate(t, sampleXML))
		default:
			http.NotFound(w, r)
		}
	}))
	defer biliServer.Close()

	cdnServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertFullBrowserHeaders(t, r, false, browserAcceptJSON)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []any{
				map[string]any{
					"title": "测试番",
					"type":  "tv",
					"sites": []any{map[string]any{"site": "bilibili", "id": "555"}},
				},
			},
		})
	}))
	defer cdnServer.Close()

	dandanServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertFullBrowserHeaders(t, r, false, browserAcceptJSON)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"animes": []any{
				map[string]any{
					"animeId":    1,
					"animeTitle": "测试番",
					"episodes":   []any{map[string]any{"episodeId": 101, "episodeTitle": "第1话"}},
				},
			},
		})
	}))
	defer dandanServer.Close()

	biliClient := NewBilibiliPublicClient(BilibiliPublicConfig{
		BangumiDataURLs:  []string{cdnServer.URL + "/data.json"},
		APIBaseURL:       biliServer.URL,
		CommentBaseURL:   biliServer.URL,
		DisablePGCSearch: true,
	}, biliServer.Client())

	cands, err := biliClient.SearchEpisodes(context.Background(), "测试番")
	if err != nil || len(cands) != 1 {
		t.Fatalf("bili SearchEpisodes() = %#v, err=%v", cands, err)
	}
	if _, err := biliClient.Comments(context.Background(), cands[0].Episodes[0].EpisodeID); err != nil {
		t.Fatalf("bili Comments() error = %v", err)
	}

	dandanClient := newTestClient(t, dandanServer)
	if _, err := dandanClient.SearchEpisodes(context.Background(), "测试番"); err != nil {
		t.Fatalf("dandan SearchEpisodes() error = %v", err)
	}
}

func TestEpisodeIDNamespacesDisjoint(t *testing.T) {
	biliID, ok := encodeBilibiliEpisodeID(1349998174)
	if !ok || !IsBilibiliEpisodeID(biliID) || IsAnimekoEpisodeID(biliID) {
		t.Fatalf("unexpected bilibili id classification: id=%d ok=%v", biliID, ok)
	}
	animekoID, ok := encodeAnimekoEpisodeID(1738540)
	if !ok || !IsAnimekoEpisodeID(animekoID) || IsBilibiliEpisodeID(animekoID) {
		t.Fatalf("unexpected animeko id classification: id=%d ok=%v", animekoID, ok)
	}
	if IsBilibiliEpisodeID(101) || IsAnimekoEpisodeID(101) {
		t.Fatalf("dandanplay episode id 101 misclassified")
	}
	if _, ok := decodeBilibiliEpisodeID(animekoID); ok {
		t.Fatalf("decodeBilibiliEpisodeID accepted animeko id %d", animekoID)
	}
	if _, ok := decodeAnimekoEpisodeID(biliID); ok {
		t.Fatalf("decodeAnimekoEpisodeID accepted bilibili id %d", biliID)
	}
}

func TestEndpointURLForPreservesNestedProxyScheme(t *testing.T) {
	params := url.Values{}
	params.Set("anime", "test")

	cases := []struct {
		name     string
		baseURL  string
		endpoint string
		want     string
	}{
		{
			name:     "standard root",
			baseURL:  "https://api.dandanplay.net",
			endpoint: "/api/v2/search/episodes",
			want:     "https://api.dandanplay.net/api/v2/search/episodes?anime=test",
		},
		{
			name:     "trailing slash",
			baseURL:  "https://api.dandanplay.net/",
			endpoint: "/api/v2/search/episodes",
			want:     "https://api.dandanplay.net/api/v2/search/episodes?anime=test",
		},
		{
			name:     "cors proxy with embedded https scheme",
			baseURL:  "https://ddplay-api.930524.xyz/cors/https://api.dandanplay.net",
			endpoint: "/api/v2/search/episodes",
			want:     "https://ddplay-api.930524.xyz/cors/https://api.dandanplay.net/api/v2/search/episodes?anime=test",
		},
		{
			name:     "cors proxy with trailing slash",
			baseURL:  "https://ddplay-api.930524.xyz/cors/https://api.dandanplay.net/",
			endpoint: "/api/v2/search/episodes",
			want:     "https://ddplay-api.930524.xyz/cors/https://api.dandanplay.net/api/v2/search/episodes?anime=test",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := endpointURLFor(tc.baseURL, tc.endpoint, params)
			if err != nil {
				t.Fatalf("endpointURLFor() error = %v", err)
			}
			if got != tc.want {
				t.Fatalf("endpointURLFor() = %q, want %q", got, tc.want)
			}
		})
	}
}

type stubEpisodeProvider struct {
	searchFn func(ctx context.Context, query string) ([]AnimeCandidate, error)
}

func (s *stubEpisodeProvider) SearchEpisodes(ctx context.Context, query string) ([]AnimeCandidate, error) {
	return s.searchFn(ctx, query)
}

func (s *stubEpisodeProvider) Comments(context.Context, int64) (CommentsResult, error) {
	return CommentsResult{}, nil
}

func TestServiceParallelPublicSearchPriorityAndTimeout(t *testing.T) {
	biliEpID := bilibiliEpisodeIDBase + 1001
	animekoEpID := animekoEpisodeIDBase + 2002

	biliHit := []AnimeCandidate{{
		AnimeID:         bilibiliAnimeIDBase + 10,
		AnimeTitle:      "测试动画",
		Type:            "tvseries",
		TypeDescription: "Bilibili",
		Episodes:        []EpisodeCandidate{{EpisodeID: biliEpID, EpisodeTitle: "第1话"}},
	}}
	animekoHit := []AnimeCandidate{{
		AnimeID:         animekoAnimeIDBase + 20,
		AnimeTitle:      "测试动画",
		Type:            "tvseries",
		TypeDescription: "Animeko",
		Episodes:        []EpisodeCandidate{{EpisodeID: animekoEpID, EpisodeTitle: "第1话"}},
	}}
	input := SearchInput{
		Path:  "/Anime/测试动画/S01E01.mp4",
		Media: &MediaMetadata{Name: "S01E01.mp4", ParentName: "测试动画"},
	}

	t.Run("prefers Bilibili when Bilibili finishes within priority window even if Animeko is faster", func(t *testing.T) {
		svc := NewServiceWithConfig(ServiceConfig{
			PublicProvider: &stubEpisodeProvider{searchFn: func(ctx context.Context, _ string) ([]AnimeCandidate, error) {
				time.Sleep(50 * time.Millisecond)
				return biliHit, nil
			}},
			AnimekoProvider: &stubEpisodeProvider{searchFn: func(ctx context.Context, _ string) ([]AnimeCandidate, error) {
				time.Sleep(10 * time.Millisecond)
				return animekoHit, nil
			}},
			PublicFirst:           true,
			PublicPriorityTimeout: 250 * time.Millisecond,
		})

		res, err := svc.Search(context.Background(), input)
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if res.Status != MatchStatusMatched || res.EpisodeID != biliEpID {
			t.Fatalf("got episode %d (status=%s), want Bilibili episode %d", res.EpisodeID, res.Status, biliEpID)
		}
	})

	t.Run("falls back to Animeko immediately at priority timeout when Bilibili stalls", func(t *testing.T) {
		svc := NewServiceWithConfig(ServiceConfig{
			PublicProvider: &stubEpisodeProvider{searchFn: func(ctx context.Context, _ string) ([]AnimeCandidate, error) {
				select {
				case <-time.After(800 * time.Millisecond):
					return biliHit, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}},
			AnimekoProvider: &stubEpisodeProvider{searchFn: func(ctx context.Context, _ string) ([]AnimeCandidate, error) {
				time.Sleep(10 * time.Millisecond)
				return animekoHit, nil
			}},
			PublicFirst:           true,
			PublicPriorityTimeout: 100 * time.Millisecond,
		})

		start := time.Now()
		res, err := svc.Search(context.Background(), input)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if res.Status != MatchStatusMatched || res.EpisodeID != animekoEpID {
			t.Fatalf("got episode %d (status=%s), want Animeko episode %d", res.EpisodeID, res.Status, animekoEpID)
		}
		if elapsed > 400*time.Millisecond {
			t.Fatalf("elapsed = %s, expected cut off around 100ms priority timeout", elapsed)
		}
	})

	t.Run("returns Animeko immediately when Bilibili misses quickly before priority timeout", func(t *testing.T) {
		svc := NewServiceWithConfig(ServiceConfig{
			PublicProvider: &stubEpisodeProvider{searchFn: func(ctx context.Context, _ string) ([]AnimeCandidate, error) {
				time.Sleep(30 * time.Millisecond)
				return nil, nil
			}},
			AnimekoProvider: &stubEpisodeProvider{searchFn: func(ctx context.Context, _ string) ([]AnimeCandidate, error) {
				time.Sleep(10 * time.Millisecond)
				return animekoHit, nil
			}},
			PublicFirst:           true,
			PublicPriorityTimeout: 1 * time.Second,
		})

		start := time.Now()
		res, err := svc.Search(context.Background(), input)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if res.Status != MatchStatusMatched || res.EpisodeID != animekoEpID {
			t.Fatalf("got episode %d, want Animeko episode %d", res.EpisodeID, animekoEpID)
		}
		if elapsed > 300*time.Millisecond {
			t.Fatalf("elapsed = %s, should not wait full 1s timeout after Bilibili missed", elapsed)
		}
	})

	t.Run("cuts off stalled Bilibili at priority timeout and falls through to Dandanplay when Animeko misses", func(t *testing.T) {
		dandanServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"animes": []any{
					map[string]any{
						"animeId":    88,
						"animeTitle": "测试动画",
						"episodes":   []any{map[string]any{"episodeId": 8801, "episodeTitle": "第1话"}},
					},
				},
			})
		}))
		defer dandanServer.Close()

		svc := NewServiceWithConfig(ServiceConfig{
			PublicProvider: &stubEpisodeProvider{searchFn: func(ctx context.Context, _ string) ([]AnimeCandidate, error) {
				select {
				case <-time.After(800 * time.Millisecond):
					return biliHit, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}},
			AnimekoProvider: &stubEpisodeProvider{searchFn: func(ctx context.Context, _ string) ([]AnimeCandidate, error) {
				time.Sleep(10 * time.Millisecond)
				return nil, nil
			}},
			DandanplayClient:      newTestClient(t, dandanServer),
			PublicFirst:           true,
			PublicPriorityTimeout: 100 * time.Millisecond,
		})

		start := time.Now()
		res, err := svc.Search(context.Background(), input)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if res.Status != MatchStatusMatched || res.EpisodeID != 8801 {
			t.Fatalf("got episode %d, want Dandanplay episode 8801", res.EpisodeID)
		}
		if elapsed > 400*time.Millisecond {
			t.Fatalf("elapsed = %s, expected cut off around 100ms before Dandanplay fallback", elapsed)
		}
	})
}

func TestAnimekoV2DualPoolMergeAndPendingRetry(t *testing.T) {
	epID, ok := encodeAnimekoEpisodeID(1738540)
	if !ok {
		t.Fatal("failed to encode episode id")
	}

	t.Run("merges ani and dandanplay pools after PENDING retry", func(t *testing.T) {
		var aniCalls, ddCalls atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assertFullBrowserHeaders(t, r, false, browserAcceptJSON)
			switch r.URL.Path {
			case "/v2/danmaku/episodes/1738540/ani":
				aniCalls.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": "READY",
					"items": []any{
						map[string]any{"id": "a-1", "playTime": 12000, "color": -1, "text": "Ani社区弹幕", "location": "NORMAL", "origin": "ANIMEKO"},
						map[string]any{"id": "a-1", "playTime": 12000, "color": -1, "text": "重复去重", "location": "NORMAL", "origin": "ANIMEKO"},
					},
				})
			case "/v2/danmaku/episodes/1738540/dandanplay":
				n := ddCalls.Add(1)
				if n == 1 {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"status":            "PENDING",
						"retryAfterSeconds": 1,
						"items":             []any{},
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status":              "READY",
					"dandanplayEpisodeId": 193080006,
					"items": []any{
						map[string]any{"id": "dd-1", "playTime": 2500, "color": 16711680, "text": "簽", "location": "TOP", "origin": "BAHA"},
						map[string]any{"id": "dd-2", "playTime": 30000, "color": 255, "text": "底部评论", "location": "BOTTOM", "origin": "DANDANPLAY"},
					},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		client := NewAnimekoPublicClient(AnimekoPublicConfig{
			DanmakuBaseURLs: []string{server.URL},
		}, server.Client())
		client.pendingRetryDelay = func(int) time.Duration { return 5 * time.Millisecond }

		res, err := client.Comments(context.Background(), epID)
		if err != nil {
			t.Fatalf("Comments() error = %v", err)
		}
		if res.Partial {
			t.Fatalf("Partial = true, want false")
		}
		if res.Count != 3 || len(res.Comments) != 3 {
			t.Fatalf("got %d comments (%#v), want 3", res.Count, res.Comments)
		}
		if res.Comments[0].Text != "簽" || res.Comments[0].Time != 2.5 || res.Comments[0].Mode != 1 || res.Comments[0].Color != "#ff0000" {
			t.Fatalf("comment[0] = %#v", res.Comments[0])
		}
		if res.Comments[1].Text != "Ani社区弹幕" || res.Comments[1].Time != 12 || res.Comments[1].Color != "#ffffff" {
			t.Fatalf("comment[1] = %#v", res.Comments[1])
		}
		if res.Comments[2].Text != "底部评论" || res.Comments[2].Time != 30 || res.Comments[2].Mode != 2 || res.Comments[2].Color != "#0000ff" {
			t.Fatalf("comment[2] = %#v", res.Comments[2])
		}
		if aniCalls.Load() != 1 || ddCalls.Load() != 2 {
			t.Fatalf("calls ani=%d dd=%d, want 1 and 2", aniCalls.Load(), ddCalls.Load())
		}
	})

	t.Run("returns ani pool as non-partial when dandanplay is UNMATCHED", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v2/danmaku/episodes/1738540/ani":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": "READY",
					"items":  []any{map[string]any{"id": "a-1", "playTime": 1000, "color": 16777215, "text": "only ani", "location": "NORMAL", "origin": "ANIMEKO"}},
				})
			case "/v2/danmaku/episodes/1738540/dandanplay":
				_ = json.NewEncoder(w).Encode(map[string]any{"status": "UNMATCHED", "items": []any{}})
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		client := NewAnimekoPublicClient(AnimekoPublicConfig{DanmakuBaseURLs: []string{server.URL}}, server.Client())
		res, err := client.Comments(context.Background(), epID)
		if err != nil {
			t.Fatalf("Comments() error = %v", err)
		}
		if res.Partial || res.Count != 1 || res.Comments[0].Text != "only ani" {
			t.Fatalf("res = %#v", res)
		}
	})

	t.Run("marks result partial when dandanplay stays PENDING or UNAVAILABLE", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v2/danmaku/episodes/1738540/ani":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": "READY",
					"items":  []any{map[string]any{"id": "a-1", "playTime": 1000, "color": 16777215, "text": "ani ok", "location": "NORMAL", "origin": "ANIMEKO"}},
				})
			case "/v2/danmaku/episodes/1738540/dandanplay":
				_ = json.NewEncoder(w).Encode(map[string]any{"status": "PENDING", "retryAfterSeconds": 1, "items": []any{}})
			default:
				http.NotFound(w, r)
			}
		}))
		defer server.Close()

		client := NewAnimekoPublicClient(AnimekoPublicConfig{DanmakuBaseURLs: []string{server.URL}}, server.Client())
		client.pendingRetryDelay = func(int) time.Duration { return 2 * time.Millisecond }
		client.poolPendingTimeout = 50 * time.Millisecond

		res, err := client.Comments(context.Background(), epID)
		if err != nil {
			t.Fatalf("Comments() error = %v", err)
		}
		if !res.Partial || res.Count != 1 || res.Comments[0].Text != "ani ok" {
			t.Fatalf("res = %#v, want Partial=true with ani comment", res)
		}
	})
}
