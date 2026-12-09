package danmaku

import (
	"bytes"
	"compress/flate"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func compressRawDeflate(t *testing.T, plain string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w, err := flate.NewWriter(&buf, flate.DefaultCompression)
	if err != nil {
		t.Fatalf("flate.NewWriter() error = %v", err)
	}
	if _, err := w.Write([]byte(plain)); err != nil {
		t.Fatalf("flate write error = %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("flate close error = %v", err)
	}
	return buf.Bytes()
}

func TestPublicBilibiliMatchesFrierenPathAndCachesWithoutCallingDandanplay(t *testing.T) {
	var bangumiCalls, reviewCalls, sectionCalls, xmlCalls, dandanCalls atomic.Int32

	const sampleXML = `<?xml version="1.0" encoding="UTF-8"?><i>` +
		`<d p="12.5,1,25,16777215,1700000000,0,abc,101">阿乌拉，自尽吧</d>` +
		`<d p="5.0,5,25,16711680,1700000001,0,def,102">名场面打卡</d>` +
		`<d p="12.5,1,25,16777215,1700000000,0,abc,101">duplicate dmid</d>` +
		`<d p="20.0,4,25,255,1700000002,0,ghi,103">底部弹幕</d>` +
		`<d p="25.0,7,25,16777215,1700000003,0,jkl,104">advanced skipped</d>` +
		`</i>`

	publicServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bangumi-data.json":
			bangumiCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []any{
					map[string]any{
						"title": "葬送のフリーレン",
						"titleTranslate": map[string]any{
							"zh-Hans": []string{"葬送的芙莉莲"},
							"zh-Hant": []string{"葬送的芙莉蓮"},
							"en":      []string{"Frieren: Beyond Journey's End"},
						},
						"type": "tv",
						"sites": []any{
							map[string]any{"site": "bilibili", "id": "21087073"},
						},
					},
				},
			})
		case "/pgc/review/user":
			reviewCalls.Add(1)
			if got := r.URL.Query().Get("media_id"); got != "21087073" {
				t.Fatalf("media_id = %q, want 21087073", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"result": map[string]any{
					"media": map[string]any{
						"season_id": 46089,
						"title":     "葬送的芙莉莲",
						"type_name": "番剧",
					},
				},
			})
		case "/pgc/web/season/section":
			sectionCalls.Add(1)
			if got := r.URL.Query().Get("season_id"); got != "46089" {
				t.Fatalf("season_id = %q, want 46089", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"result": map[string]any{
					"main_section": map[string]any{
						"title": "正片",
						"episodes": []any{
							map[string]any{"cid": 1339446971, "title": "1", "long_title": "冒险的终点"},
							map[string]any{"cid": 1349998174, "title": "9", "long_title": "断头台阿乌拉"},
						},
					},
					"section": []any{
						map[string]any{
							"title": "预告",
							"episodes": []any{
								map[string]any{"cid": 999999, "title": "1", "long_title": "PV1", "badge": "预告"},
							},
						},
						map[string]any{
							"title": "SP",
							"episodes": []any{
								map[string]any{"cid": 1350000001, "title": "1", "long_title": "特别篇"},
							},
						},
					},
				},
			})
		case "/1349998174.xml":
			xmlCalls.Add(1)
			_, _ = w.Write(compressRawDeflate(t, sampleXML))
		default:
			http.NotFound(w, r)
		}
	}))
	defer publicServer.Close()

	dandanServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dandanCalls.Add(1)
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"errorCode":429,"success":false,"errorMessage":"quota reached"}`))
	}))
	defer dandanServer.Close()

	publicClient := NewBilibiliPublicClient(BilibiliPublicConfig{
		BangumiDataURLs:  []string{publicServer.URL + "/bangumi-data.json"},
		APIBaseURL:       publicServer.URL,
		CommentBaseURL:   publicServer.URL,
		DisablePGCSearch: true,
	}, publicServer.Client())

	dandanClient := newTestClient(t, dandanServer)
	service := NewServiceWithConfig(ServiceConfig{
		PublicProvider:   publicClient,
		DandanplayClient: dandanClient,
		PublicFirst:      true,
	})

	input := SearchInput{
		Path: "/GDrive/ani/Bangumi/2023-10_葬送的芙莉莲/[S01E09][北宇治字幕组]%20葬送的芙莉莲%20-%20断头台阿乌拉.mp4",
		Media: &MediaMetadata{
			Name:       "[S01E09][北宇治字幕组]%20葬送的芙莉莲%20-%20断头台阿乌拉.mp4",
			ParentName: "2023-10_葬送的芙莉莲",
		},
	}

	result, err := service.Search(context.Background(), input)
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	wantEpisodeID := bilibiliEpisodeIDBase + 1349998174
	if result.Status != MatchStatusMatched {
		t.Fatalf("status = %q, want matched (result=%#v)", result.Status, result)
	}
	if result.EpisodeID != wantEpisodeID {
		t.Fatalf("episode_id = %d, want %d", result.EpisodeID, wantEpisodeID)
	}
	if result.Match == nil || result.Match.AnimeTitle != "葬送的芙莉莲" || result.Match.EpisodeTitle != "第9话 断头台阿乌拉" {
		t.Fatalf("match = %#v", result.Match)
	}
	if dandanCalls.Load() != 0 {
		t.Fatalf("dandanplay calls = %d, want 0", dandanCalls.Load())
	}

	// Fetch comments from public Bilibili XML
	comments, err := service.Comments(context.Background(), result.EpisodeID)
	if err != nil {
		t.Fatalf("Comments() error = %v", err)
	}
	if comments.Count != 3 || len(comments.Comments) != 3 {
		t.Fatalf("comments = %#v, want 3 deduplicated items", comments)
	}
	if comments.Comments[0].Text != "名场面打卡" || comments.Comments[0].Mode != 1 || comments.Comments[0].Color != "#ff0000" {
		t.Fatalf("first comment = %#v", comments.Comments[0])
	}
	if comments.Comments[1].Text != "阿乌拉，自尽吧" || comments.Comments[1].Mode != 0 || comments.Comments[1].Color != "#ffffff" {
		t.Fatalf("second comment = %#v", comments.Comments[1])
	}
	if comments.Comments[2].Text != "底部弹幕" || comments.Comments[2].Mode != 2 || comments.Comments[2].Color != "#0000ff" {
		t.Fatalf("third comment = %#v", comments.Comments[2])
	}

	// Second call hits in-memory cache without re-fetching upstream
	if _, err := service.Search(context.Background(), input); err != nil {
		t.Fatalf("cached Search() error = %v", err)
	}
	if _, err := service.Comments(context.Background(), result.EpisodeID); err != nil {
		t.Fatalf("cached Comments() error = %v", err)
	}
	if bangumiCalls.Load() != 1 || reviewCalls.Load() != 1 || sectionCalls.Load() != 1 || xmlCalls.Load() != 1 {
		t.Fatalf("unexpected upstream call counts: bangumi=%d review=%d section=%d xml=%d",
			bangumiCalls.Load(), reviewCalls.Load(), sectionCalls.Load(), xmlCalls.Load())
	}

	// English alias path also matches the same public Bilibili episode
	enRes, err := service.Search(context.Background(), SearchInput{
		Path: "/Anime/Frieren Beyond Journey's End/Season 1/S01E09.mkv",
		Media: &MediaMetadata{
			Name:       "S01E09.mkv",
			ParentName: "Season 1",
		},
	})
	if err != nil {
		t.Fatalf("english alias Search() error = %v", err)
	}
	if enRes.Status != MatchStatusMatched || enRes.EpisodeID != wantEpisodeID {
		t.Fatalf("english alias result = %#v, want episode %d", enRes, wantEpisodeID)
	}

	// Special episode SP01 resolves to SP section CID while skipping PV section
	spRes, err := service.Search(context.Background(), SearchInput{
		Path: "/Anime/葬送的芙莉莲/SP/SP01.mkv",
		Media: &MediaMetadata{
			Name:       "SP01.mkv",
			ParentName: "SP",
		},
	})
	if err != nil {
		t.Fatalf("special Search() error = %v", err)
	}
	if spRes.Status != MatchStatusMatched || spRes.EpisodeID != bilibiliEpisodeIDBase+1350000001 {
		t.Fatalf("special result = %#v", spRes)
	}
}

func TestPublicBilibiliPGCSearchAndListSOFallback(t *testing.T) {
	const sampleXML = `<?xml version="1.0" encoding="UTF-8"?><i><d p="3.0,1,25,16777215,1700000000,0,a,501">弹幕来自list.so</d></i>`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bangumi-data.json":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
		case "/x/frontend/finger/spi":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"b_3": "TEST-BUVID3"},
			})
		case "/x/web-interface/search/type":
			if r.Header.Get("Cookie") != "buvid3=TEST-BUVID3" {
				t.Fatalf("Cookie = %q, want buvid3=TEST-BUVID3", r.Header.Get("Cookie"))
			}
			if r.URL.Query().Get("search_type") == "media_bangumi" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"result": []any{
							map[string]any{
								"season_id":        55555,
								"title":            `<em class="keyword">某新作动画</em>`,
								"season_type_name": "番剧",
							},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"result": []any{}}})
		case "/pgc/web/season/section":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"result": map[string]any{
					"main_section": map[string]any{
						"episodes": []any{
							map[string]any{"cid": 888888, "title": "2", "long_title": "第二话"},
						},
					},
				},
			})
		case "/888888.xml":
			http.Error(w, "edge unavailable", http.StatusBadGateway)
		case "/x/v1/dm/list.so":
			if r.URL.Query().Get("oid") != "888888" {
				t.Fatalf("oid = %q, want 888888", r.URL.Query().Get("oid"))
			}
			_, _ = w.Write(compressRawDeflate(t, sampleXML))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	publicClient := NewBilibiliPublicClient(BilibiliPublicConfig{
		BangumiDataURLs: []string{server.URL + "/bangumi-data.json"},
		APIBaseURL:      server.URL,
		CommentBaseURL:  server.URL,
	}, server.Client())

	service := NewServiceWithConfig(ServiceConfig{
		PublicProvider: publicClient,
		PublicFirst:    true,
	})

	res, err := service.Search(context.Background(), SearchInput{
		Path:  "/Anime/某新作动画/02.mkv",
		Media: &MediaMetadata{Name: "02.mkv", ParentName: "某新作动画"},
	})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if res.Status != MatchStatusMatched || res.EpisodeID != bilibiliEpisodeIDBase+888888 {
		t.Fatalf("result = %#v", res)
	}

	comments, err := service.Comments(context.Background(), res.EpisodeID)
	if err != nil {
		t.Fatalf("Comments() error = %v", err)
	}
	if comments.Count != 1 || comments.Comments[0].Text != "弹幕来自list.so" {
		t.Fatalf("comments = %#v", comments)
	}
}

func TestServiceFallsBackToDandanplayWhenPublicMisses(t *testing.T) {
	publicServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bangumi-data.json" {
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
			return
		}
		http.NotFound(w, r)
	}))
	defer publicServer.Close()

	dandanServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/search/episodes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"animes": []any{
					map[string]any{
						"animeId":    77,
						"animeTitle": "Rare Show",
						"episodes": []any{
							map[string]any{"episodeId": 770001, "episodeTitle": "第1话"},
						},
					},
				},
			})
		case "/api/v2/comment/770001":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"comments": []any{
					map[string]any{"cid": 1, "p": "1.0,1,16777215,u", "m": "from dandan"},
				},
			})
		case "/api/v2/related/770001":
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "relateds": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer dandanServer.Close()

	publicClient := NewBilibiliPublicClient(BilibiliPublicConfig{
		BangumiDataURLs:  []string{publicServer.URL + "/bangumi-data.json"},
		APIBaseURL:       publicServer.URL,
		CommentBaseURL:   publicServer.URL,
		DisablePGCSearch: true,
	}, publicServer.Client())

	service := NewServiceWithConfig(ServiceConfig{
		PublicProvider:   publicClient,
		DandanplayClient: newTestClient(t, dandanServer),
		PublicFirst:      true,
	})

	res, err := service.Search(context.Background(), SearchInput{
		Path:  "/Shows/Rare Show/S01E01.mkv",
		Media: &MediaMetadata{Name: "S01E01.mkv", ParentName: "Rare Show"},
	})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if res.Status != MatchStatusMatched || res.EpisodeID != 770001 {
		t.Fatalf("result = %#v, want dandanplay episode 770001", res)
	}

	comments, err := service.Comments(context.Background(), 770001)
	if err != nil {
		t.Fatalf("Comments() error = %v", err)
	}
	if comments.Count != 1 || comments.Comments[0].Text != "from dandan" {
		t.Fatalf("comments = %#v", comments)
	}
}

func TestClientMultiURLFailoverCooldownAndSignature(t *testing.T) {
	var primaryCalls, secondaryCalls atomic.Int32
	fixedNow := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryCalls.Add(1)
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"errorCode":429,"success":false,"errorMessage":"quota exceeded"}`))
	}))
	defer primary.Close()

	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondaryCalls.Add(1)
		if got := r.Header.Get("X-AppId"); got != "my-app" {
			t.Fatalf("X-AppId = %q, want my-app", got)
		}
		if got := r.Header.Get("X-Timestamp"); got != "1796817600" {
			t.Fatalf("X-Timestamp = %q, want 1796817600", got)
		}
		sum := sha256.Sum256([]byte("my-app" + "1796817600" + "/api/v2/search/episodes" + "my-secret"))
		wantSig := base64.StdEncoding.EncodeToString(sum[:])
		if got := r.Header.Get("X-Signature"); got != wantSig {
			t.Fatalf("X-Signature = %q, want %q", got, wantSig)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": true,
			"animes": []any{
				map[string]any{
					"animeId":    5,
					"animeTitle": "Backup Hit",
					"episodes":   []any{map[string]any{"episodeId": 501, "episodeTitle": "第1话"}},
				},
			},
		})
	}))
	defer secondary.Close()

	client, err := NewClientWithConfig(ClientConfig{
		BaseURLs:  ParseBaseURLs(primary.URL + "\n" + secondary.URL),
		AppID:     "my-app",
		AppSecret: "my-secret",
	}, primary.Client())
	if err != nil {
		t.Fatalf("NewClientWithConfig() error = %v", err)
	}
	client.now = func() time.Time { return fixedNow }

	// First call hits primary (429 -> enters cooldown), then fails over to secondary.
	items, err := client.SearchEpisodes(context.Background(), "Backup Hit")
	if err != nil {
		t.Fatalf("first SearchEpisodes() error = %v", err)
	}
	if len(items) != 1 || items[0].AnimeID != 5 {
		t.Fatalf("items = %#v", items)
	}

	// Second call skips primary while it is still in cooldown.
	if _, err := client.SearchEpisodes(context.Background(), "Backup Hit"); err != nil {
		t.Fatalf("second SearchEpisodes() error = %v", err)
	}
	if primaryCalls.Load() != 1 {
		t.Fatalf("primaryCalls = %d, want 1 (should stay in cooldown)", primaryCalls.Load())
	}
	if secondaryCalls.Load() != 2 {
		t.Fatalf("secondaryCalls = %d, want 2", secondaryCalls.Load())
	}

	// Verify single-endpoint 429 returns RateLimitError and stays in cooldown.
	singleClient, err := NewClient(primary.URL, primary.Client())
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	singleClient.now = func() time.Time { return fixedNow }
	_, err = singleClient.SearchEpisodes(context.Background(), "Test")
	var rlErr *RateLimitError
	if !errors.As(err, &rlErr) {
		t.Fatalf("err = %v, want *RateLimitError", err)
	}
	beforeCalls := primaryCalls.Load()
	_, err = singleClient.SearchEpisodes(context.Background(), "Test")
	if !errors.As(err, &rlErr) {
		t.Fatalf("cooldown err = %v, want *RateLimitError", err)
	}
	if primaryCalls.Load() != beforeCalls {
		t.Fatalf("rate-limited single endpoint was still called during cooldown")
	}
}
