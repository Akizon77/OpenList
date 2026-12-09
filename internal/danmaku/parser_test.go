package danmaku

import (
	"reflect"
	"testing"
)

func TestParseName(t *testing.T) {
	tests := []struct {
		name         string
		file         string
		parent       string
		query        string
		queries      []string
		episodeTitle string
		season       *int
		episode      *int
	}{
		{
			name:    "season episode release name",
			file:    "Show.Name.S02E07.1080p.WEB-DL.mkv",
			parent:  "Show Name",
			query:   "Show Name",
			season:  intPointerValue(2),
			episode: intPointerValue(7),
		},
		{
			name:    "chinese episode and parent season",
			file:    "孤独摇滚 第3集 [1080p].mkv",
			parent:  "孤独摇滚 Season 1",
			query:   "孤独摇滚",
			season:  intPointerValue(1),
			episode: intPointerValue(3),
		},
		{
			name:    "special episode",
			file:    "Series S00E02.mkv",
			query:   "Series",
			season:  intPointerValue(0),
			episode: intPointerValue(2),
		},
		{
			name:    "parent fallback for generic file",
			file:    "01.mkv",
			parent:  "Another Show",
			query:   "Another Show",
			episode: intPointerValue(1),
		},
		{
			name:         "prefix season episode with fansub and episode title",
			file:         "[S01E05][北宇治字幕组] 葬送的芙莉莲 - 死者的幻影.mp4",
			query:        "葬送的芙莉莲",
			queries:      []string{"葬送的芙莉莲", "葬送的芙莉莲 死者的幻影"},
			episodeTitle: "死者的幻影",
			season:       intPointerValue(1),
			episode:      intPointerValue(5),
		},
		{
			name:         "fansub group before prefix season episode",
			file:         "[北宇治字幕组][S01E05] 葬送的芙莉莲 - 死者的幻影.mp4",
			query:        "葬送的芙莉莲",
			queries:      []string{"葬送的芙莉莲", "葬送的芙莉莲 死者的幻影"},
			episodeTitle: "死者的幻影",
			season:       intPointerValue(1),
			episode:      intPointerValue(5),
		},
		{
			name:         "plex middle season episode format",
			file:         "葬送的芙莉莲 - S01E05 - 死者的幻影.mp4",
			query:        "葬送的芙莉莲",
			queries:      []string{"葬送的芙莉莲"},
			episodeTitle: "死者的幻影",
			season:       intPointerValue(1),
			episode:      intPointerValue(5),
		},
		{
			name:    "bilingual fullwidth slash fansub release",
			file:    "[Lilith-Raws] 葬送的芙莉莲 ／ Sousou no Frieren - 05 [Baha][WEB-DL][1080p][AVC AAC][CHT].mp4",
			query:   "葬送的芙莉莲",
			queries: []string{"葬送的芙莉莲", "Sousou no Frieren"},
			episode: intPointerValue(5),
		},
		{
			name:    "bilingual underscore fansub release",
			file:    "[LoliHouse] 葬送的芙莉莲 _ Sousou no Frieren - 05 [WebRip 1080p HEVC-10bit AAC].mkv",
			query:   "葬送的芙莉莲",
			queries: []string{"葬送的芙莉莲", "Sousou no Frieren"},
			episode: intPointerValue(5),
		},
		{
			name:    "all bracketed square brackets",
			file:    "[动漫国字幕组&澄空学园][葬送的芙莉莲][05][1080P][简体][MP4].mp4",
			query:   "葬送的芙莉莲",
			queries: []string{"葬送的芙莉莲"},
			episode: intPointerValue(5),
		},
		{
			name:    "all bracketed lenticular brackets with promo tag",
			file:    "【幻樱字幕组】【4月新番】【孤独摇滚！】【03】【GB_MP4】【1920X1080】.mp4",
			query:   "孤独摇滚！",
			queries: []string{"孤独摇滚！"},
			episode: intPointerValue(3),
		},
		{
			name:    "all bracketed english title",
			file:    "[Nekomoe kissaten][Bocchi the Rock!][03][1080p][JPSC].mp4",
			query:   "Bocchi the Rock!",
			queries: []string{"Bocchi the Rock!"},
			episode: intPointerValue(3),
		},
		{
			name:         "scene release with episode title and audio channels",
			file:         "Show.Name.S02E07.Episode.Title.1080p.WEB-DL.DDP5.1.H.264-GROUP.mkv",
			query:        "Show Name",
			episodeTitle: "Episode Title",
			season:       intPointerValue(2),
			episode:      intPointerValue(7),
		},
		{
			name:    "scene movie release does not treat ddp5.1 as episode",
			file:    "Movie.2024.1080p.WEB-DL.DDP5.1.H.264-GROUP.mkv",
			query:   "Movie 2024",
			queries: []string{"Movie 2024", "Movie"},
		},
		{
			name:    "trailing s in word does not match season",
			file:    "Friends 01.mkv",
			query:   "Friends",
			queries: []string{"Friends"},
			episode: intPointerValue(1),
		},
		{
			name:    "chinese season liang and chinese episode",
			file:    "孤独摇滚 第两季 第12话.mkv",
			query:   "孤独摇滚",
			season:  intPointerValue(2),
			episode: intPointerValue(12),
		},
		{
			name:    "chinese hundred zero one episode",
			file:    "番名 第一百零一话.mkv",
			query:   "番名",
			episode: intPointerValue(101),
		},
		{
			name:    "bracketed ep with version suffix",
			file:    "番名 [EP05v2].mkv",
			query:   "番名",
			episode: intPointerValue(5),
		},
		{
			name:    "special sp02 tag",
			file:    "番名 SP02.mkv",
			query:   "番名",
			season:  intPointerValue(0),
			episode: intPointerValue(2),
		},
		{
			name:    "multi episode span uses first episode",
			file:    "Show.S01E05-E06.mkv",
			query:   "Show",
			season:  intPointerValue(1),
			episode: intPointerValue(5),
		},
		{
			name:    "numeric title 86 is not split as standalone query",
			file:    "86 - Eighty Six - 05.mkv",
			query:   "86 Eighty Six",
			queries: []string{"86 Eighty Six"},
			episode: intPointerValue(5),
		},
		{
			name:    "title containing 100 preserves 100",
			file:    "Mob Psycho 100 - 05.mkv",
			query:   "Mob Psycho 100",
			queries: []string{"Mob Psycho 100"},
			episode: intPointerValue(5),
		},
		{
			name:    "slash title without spaces and subtitle bracket",
			file:    "Fate/stay night [Unlimited Blade Works] - 05.mkv",
			query:   "Fate/stay night Unlimited Blade Works",
			queries: []string{"Fate/stay night Unlimited Blade Works", "Fate/stay night"},
			episode: intPointerValue(5),
		},
		{
			name:    "parenthesized movie year strips year first",
			file:    "千与千寻 (2001) [1080p].mkv",
			query:   "千与千寻",
			queries: []string{"千与千寻", "千与千寻 2001"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := ParseName(test.file, test.parent)
			if got.Query != test.query {
				t.Fatalf("query = %q, want %q (queries=%#v)", got.Query, test.query, got.Queries)
			}
			if test.queries != nil && !reflect.DeepEqual(got.Queries, test.queries) {
				t.Fatalf("queries = %#v, want %#v", got.Queries, test.queries)
			}
			if test.episodeTitle != "" && got.EpisodeTitle != test.episodeTitle {
				t.Fatalf("episodeTitle = %q, want %q", got.EpisodeTitle, test.episodeTitle)
			}
			assertOptionalInt(t, "season", got.SeasonNumber, test.season)
			assertOptionalInt(t, "episode", got.EpisodeNumber, test.episode)
		})
	}
}

func TestParseMediaNameWithMultiLevelPaths(t *testing.T) {
	tests := []struct {
		name    string
		path    string
		file    string
		parent  string
		query   string
		queries []string
		season  *int
		episode *int
	}{
		{
			name:    "three level season folder",
			path:    "/Anime/葬送的芙莉莲/Season 1/05.mkv",
			file:    "05.mkv",
			parent:  "Season 1",
			query:   "葬送的芙莉莲",
			queries: []string{"葬送的芙莉莲"},
			season:  intPointerValue(1),
			episode: intPointerValue(5),
		},
		{
			name:    "three level specials folder",
			path:    "/番剧/葬送的芙莉莲/Specials/01.mkv",
			file:    "01.mkv",
			parent:  "Specials",
			query:   "葬送的芙莉莲",
			queries: []string{"葬送的芙莉莲"},
			season:  intPointerValue(0),
			episode: intPointerValue(1),
		},
		{
			name:    "share path strips share id",
			path:    "/@s/share123/葬送的芙莉莲/Season 1/05.mkv",
			file:    "05.mkv",
			parent:  "Season 1",
			query:   "葬送的芙莉莲",
			queries: []string{"葬送的芙莉莲"},
			season:  intPointerValue(1),
			episode: intPointerValue(5),
		},
		{
			name:    "share path at root does not use share id as series",
			path:    "/@s/share123/05.mkv",
			file:    "05.mkv",
			parent:  "share123",
			query:   "share123",
			episode: intPointerValue(5),
		},
		{
			name:    "episode title only file appends parent series fallback",
			path:    "/番剧/葬送的芙莉莲/[S01E05][北宇治字幕组] 死者的幻影.mp4",
			file:    "[S01E05][北宇治字幕组] 死者的幻影.mp4",
			parent:  "葬送的芙莉莲",
			query:   "死者的幻影",
			queries: []string{"死者的幻影", "葬送的芙莉莲"},
			season:  intPointerValue(1),
			episode: intPointerValue(5),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			parent := test.parent
			if test.name == "share path at root does not use share id as series" {
				// Simulate handle passing empty parent or share path check directly.
				ancestors := extractAncestorDirs(test.path, "")
				got := parseMediaName(test.file, ancestors)
				if got.Query != "" {
					t.Fatalf("query = %q, want empty", got.Query)
				}
				assertOptionalInt(t, "episode", got.EpisodeNumber, test.episode)
				return
			}
			ancestors := extractAncestorDirs(test.path, parent)
			got := parseMediaName(test.file, ancestors)
			if got.Query != test.query {
				t.Fatalf("query = %q, want %q (queries=%#v)", got.Query, test.query, got.Queries)
			}
			if test.queries != nil && !reflect.DeepEqual(got.Queries, test.queries) {
				t.Fatalf("queries = %#v, want %#v", got.Queries, test.queries)
			}
			assertOptionalInt(t, "season", got.SeasonNumber, test.season)
			assertOptionalInt(t, "episode", got.EpisodeNumber, test.episode)
		})
	}
}

func TestParseQueryRemovesEpisodeSuffix(t *testing.T) {
	got := ParseQuery("Series Name S02E03")
	if got.Query != "Series Name" {
		t.Fatalf("query = %q, want Series Name", got.Query)
	}
	assertOptionalInt(t, "season", got.SeasonNumber, intPointerValue(2))
	assertOptionalInt(t, "episode", got.EpisodeNumber, intPointerValue(3))

	mob := ParseQuery("Mob Psycho 100")
	if mob.Query != "Mob Psycho 100" {
		t.Fatalf("query = %q, want Mob Psycho 100", mob.Query)
	}
	assertOptionalInt(t, "mob season", mob.SeasonNumber, nil)
	assertOptionalInt(t, "mob episode", mob.EpisodeNumber, nil)
}

func TestParseNameDoesNotTreatResolutionAsEpisode(t *testing.T) {
	got := ParseName("Movie.2024.2160p.mkv", "Movies")
	if got.EpisodeNumber != nil {
		t.Fatalf("episode = %d, want nil", *got.EpisodeNumber)
	}
	if got.Query != "Movie 2024" {
		t.Fatalf("query = %q, want Movie 2024", got.Query)
	}
}

func TestParseMediaNamePercentEncodedAndAirdatePaths(t *testing.T) {
	tests := []struct {
		name         string
		path         string
		file         string
		parent       string
		query        string
		queries      []string
		episodeTitle string
		season       *int
		episode      *int
	}{
		{
			name:         "frieren percent encoded file under airdate folder",
			path:         "/GDrive/ani/Bangumi/2023-10_葬送的芙莉莲/[S01E09][北宇治字幕组]%20葬送的芙莉莲%20-%20断头台阿乌拉.mp4",
			file:         "[S01E09][北宇治字幕组]%20葬送的芙莉莲%20-%20断头台阿乌拉.mp4",
			parent:       "2023-10_葬送的芙莉莲",
			query:        "葬送的芙莉莲",
			queries:      []string{"葬送的芙莉莲", "葬送的芙莉莲 断头台阿乌拉"},
			episodeTitle: "断头台阿乌拉",
			season:       intPointerValue(1),
			episode:      intPointerValue(9),
		},
		{
			name:    "numeric episode inherits airdate stripped parent",
			path:    "/GDrive/ani/Bangumi/2023-10_葬送的芙莉莲/09.mp4",
			file:    "09.mp4",
			parent:  "2023-10_葬送的芙莉莲",
			query:   "葬送的芙莉莲",
			queries: []string{"葬送的芙莉莲"},
			episode: intPointerValue(9),
		},
		{
			name:    "percent encoded utf8 folder and chinese airdate prefix",
			path:    "/GDrive/ani/2023%E5%B9%B410%E6%9C%88_%E8%91%AC%E9%80%81%E7%9A%84%E8%8A%99%E8%8E%89%E8%8E%B2/09.mkv",
			file:    "09.mkv",
			parent:  "2023%E5%B9%B410%E6%9C%88_%E8%91%AC%E9%80%81%E7%9A%84%E8%8A%99%E8%8E%89%E8%8E%B2",
			query:   "葬送的芙莉莲",
			queries: []string{"葬送的芙莉莲"},
			episode: intPointerValue(9),
		},
		{
			name:    "deeply nested season and disc folders under airdate folder",
			path:    "/GDrive/ani/Bangumi/2023-10_葬送的芙莉莲/Season 1/Disc 1/09.mkv",
			file:    "09.mkv",
			parent:  "Disc 1",
			query:   "葬送的芙莉莲",
			queries: []string{"葬送的芙莉莲"},
			season:  intPointerValue(1),
			episode: intPointerValue(9),
		},
		{
			name:    "main episode subfolder climbs to series dir",
			path:    "/GDrive/ani/Bangumi/2023Q4_葬送的芙莉莲/正片/09.mkv",
			file:    "09.mkv",
			parent:  "正片",
			query:   "葬送的芙莉莲",
			queries: []string{"葬送的芙莉莲"},
			episode: intPointerValue(9),
		},
		{
			name:    "generic library container stops ancestor climbing",
			path:    "/MyDrive/ani/09.mkv",
			file:    "09.mkv",
			parent:  "ani",
			query:   "",
			episode: intPointerValue(9),
		},
		{
			name:    "literal percent and plus preserved",
			path:    "/Anime/Mob Psycho 100% + Bonus - 01.mkv",
			file:    "Mob Psycho 100% + Bonus - 01.mkv",
			parent:  "Anime",
			query:   "Mob Psycho 100% + Bonus",
			episode: intPointerValue(1),
		},
		{
			name:    "year title without month is not stripped",
			path:    "/Movies/2001 A Space Odyssey/2001 A Space Odyssey.mkv",
			file:    "2001 A Space Odyssey.mkv",
			parent:  "2001 A Space Odyssey",
			query:   "2001 A Space Odyssey",
			queries: []string{"2001 A Space Odyssey"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ancestors := extractAncestorDirs(test.path, test.parent)
			got := parseMediaName(test.file, ancestors)
			if got.Query != test.query {
				t.Fatalf("query = %q, want %q (queries=%#v)", got.Query, test.query, got.Queries)
			}
			if test.queries != nil && !reflect.DeepEqual(got.Queries, test.queries) {
				t.Fatalf("queries = %#v, want %#v", got.Queries, test.queries)
			}
			if test.episodeTitle != "" && got.EpisodeTitle != test.episodeTitle {
				t.Fatalf("episodeTitle = %q, want %q", got.EpisodeTitle, test.episodeTitle)
			}
			assertOptionalInt(t, "season", got.SeasonNumber, test.season)
			assertOptionalInt(t, "episode", got.EpisodeNumber, test.episode)
		})
	}
}

func intPointerValue(value int) *int {
	return &value
}

func assertOptionalInt(t *testing.T, name string, got, want *int) {
	t.Helper()
	if got == nil || want == nil {
		if got != nil || want != nil {
			t.Fatalf("%s = %v, want %v", name, got, want)
		}
		return
	}
	if *got != *want {
		t.Fatalf("%s = %d, want %d", name, *got, *want)
	}
}
