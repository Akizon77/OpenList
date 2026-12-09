package danmaku

import (
	"fmt"
	stdpath "path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxAncestorDirs = 4

var (
	seasonEpisodePattern = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\]()【】（）])(?:s(\d{1,2})[\s._-]*e(\d{1,3})(?:(?:[-~～](?:e|ep)?|(?:e|ep))\d{1,3})*(?:v\d)?|(\d{1,2})x(\d{1,3})(?:[-~～]\d{1,3})?(?:v\d)?)(?:$|[\s._\-\[\]()【】（）])`)
	specialTagPattern    = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\]()【】（）])(?:sp|ova|oad)[\s._-]*(\d{1,3})(?:v\d)?(?:$|[\s._\-\[\]()【】（）])`)
	chineseSeasonPattern = regexp.MustCompile(`第\s*([0-9零〇一二两兩三四五六七八九十百]+)\s*[季期]`)
	ordinalSeasonPattern = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\]()【】（）])(\d{1,2})(?:st|nd|rd|th)[\s._-]*season(?:$|[\s._\-\[\]()【】（）])`)
	seasonWordPattern    = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\]()【】（）])(?:season[\s._-]*(\d{1,2})|s[._-]?(\d{1,2}))(?:$|[\s._\-\[\]()【】（）])`)

	chineseEpisodePattern  = regexp.MustCompile(`(?i)第\s*([0-9零〇一二两兩三四五六七八九十百]+)\s*[话話集回](?:v\d)?`)
	episodeWordPattern     = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\]()【】（）])(?:e|ep|episode)[\s._-]*(\d{1,3})(?:[-~～](?:e|ep)?\d{1,3})?(?:v\d)?(?:$|[\s._\-\[\]()【】（）])`)
	hashEpisodePattern     = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\]()【】（）])#(\d{1,3})(?:v\d)?(?:$|[\s._\-\[\]()【】（）])`)
	dashEpisodePattern     = regexp.MustCompile(`(?i)\s+[-–—－]\s+(\d{1,4})(?:v\d)?(?:$|[\s._\-\[\]()【】（）])`)
	bracketEpisodePattern  = regexp.MustCompile(`(?i)[\[\(【（](\d{1,4})(?:v\d)?[\]\)】）]`)
	trailingEpisodePattern = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\]()【】（）])(\d{1,3})(?:v\d)?(?:$|[\s._\-\[\]()【】（）])`)

	embyIDPattern          = regexp.MustCompile(`\s*\(ID[^)]+\)\s*$`)
	bracketBlockPattern    = regexp.MustCompile(`(?:\[([^\[\]]+)\]|【([^【】]+)】)`)
	trailingBracketPattern = regexp.MustCompile(`\s*(?:\[[^\[\]]+\]|【[^【】]+】)\s*$`)
	bilingualSepPattern    = regexp.MustCompile(`(?:\s+[/|_]\s+|[／｜])`)
	spacedDashPattern      = regexp.MustCompile(`\s+[-–—－]\s+`)
	parenYearPattern       = regexp.MustCompile(`\s*[\(（]((?:19|20)\d{2})[\)）]\s*$`)
	trailingYearPattern    = regexp.MustCompile(`\s+((?:19|20)\d{2})$`)

	packTagPattern              = regexp.MustCompile(`(?:全|共)\s*\d+\s*[话話集回期季]`)
	airingTagPattern            = regexp.MustCompile(`^(?:(?:19|20)\d{2}(?:[-._/年]\s*(?:0?[1-9]|1[0-2])(?:月(?:新番)?)?|[Qq][1-4]|年?[春夏秋冬](?:番|新番)?)?|(?:\d{4}年)?\d{1,2}月(?:新番)?|新番|完结|完結|全集|合集)$`)
	leadingAirdatePrefixPattern = regexp.MustCompile(`^(?:` +
		`(?:19|20)\d{2}(?:[-._/年]\s*(?:0?[1-9]|1[0-2])(?:月(?:新番)?)?(?:[-._/]\s*(?:0?[1-9]|[12]\d|3[01])日?)?|(?:0[1-9]|1[0-2])|[Qq][1-4]|年?[春夏秋冬](?:番|新番)?)` +
		`|\((?:19|20)\d{2}(?:[-._/](?:0?[1-9]|1[0-2]))?\)` +
		`|（(?:19|20)\d{2}(?:[-._/年](?:0?[1-9]|1[0-2])月?)?）` +
		`)(?:[\s._\-–—－]+|$)`)
	dimensionTokenPattern = regexp.MustCompile(`^\d{3,4}[xX×]\d{3,4}$`)
	crc32Pattern          = regexp.MustCompile(`^[0-9A-Fa-f]{8}$`)
	dateTokenPattern      = regexp.MustCompile(`^(?:19|20)\d{2}[-./]?\d{2}[-./]?\d{2}$`)
	bracketSplitPattern   = regexp.MustCompile(`[\s._\-/&+,]+`)

	noiseTokenPattern = regexp.MustCompile(`(?i)^(?:` +
		`\d{3,4}p|` +
		`\d{3,4}[x×]\d{3,4}|` +
		`[248]k|` +
		`(?:h|x|he|avc)?26[45]|hevc|av1|vp[89]|mpeg[24]?|xvid|divx|` +
		`web[-_.]?dl|webrip|bluray|blu-ray|bdrip|brrip|dvdrip|hdtv|remux|tvrip|uhd|` +
		`aac|ac3|eac3|ddp|dd\+|dd|dts(?:-hd(?:-ma)?)?|truehd|atmos|flac|opus|mp3|lpcm|pcm|` +
		`\d(?:\.\d)?|[268]ch|` +
		`\d+(?:\.\d+)?(?:mb|gb)|` +
		`\d+(?:\.\d+)?fps|` +
		`(?:ma)?\d{1,2}bit|ma10p|hi10p|hi444pp|hdr(?:10\+?)?|dolby[ ._-]?vision|dovi|dv|sdr` +
		`)$`)
	noisePhrasePattern = regexp.MustCompile(`(?i)(?:^|[\s._\-])(?:web[-_.]?dl|webrip|bluray|blu-ray|bdrip|brrip|dvdrip|hdtv|remux|dolby[ ._-]?vision)(?:$|[\s._\-])`)
	techCutPattern     = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\]()【】（）])(?:` +
		`\d{3,4}p|` +
		`\d{3,4}[x×]\d{3,4}|` +
		`[48]k|` +
		`(?:h|x|he|avc)[._-]?26[45]|` +
		`hevc|av1|vp[89]|` +
		`web[-_.]?dl|webrip|bluray|blu-ray|bdrip|brrip|dvdrip|hdtv|remux|uhd|` +
		`(?:ddp|dd\+|eac3|ac3|dts(?:[-_.]?hd(?:[-_.]?ma)?)?|truehd|atmos|flac|aac|opus)[ ._-]*\d?(?:\.\d)?|` +
		`(?:ma)?\d{1,2}[-_]?bit|ma10p|hi10p|hi444pp|hdr10\+?|dolby[ ._-]?vision|dovi` +
		`)(?:$|[\s._\-\[\]()【】（）])`)

	maskPatterns = []*regexp.Regexp{
		regexp.MustCompile(`\d{3,4}[xX×]\d{3,4}`),
		regexp.MustCompile(`(?i)(?:h|x|he|avc)[._-]?26[45]`),
		regexp.MustCompile(`(?i)(?:ddp|dd\+|dd|aac|ac3|eac3|dts(?:[-_.]?hd(?:[-_.]?ma)?)?|flac|opus)[ ._-]?\d(?:\.\d)?`),
		regexp.MustCompile(`(?:^|[\s._\-\[\]()【】（）])[257]\.[01](?:$|[\s._\-\[\]()【】（）])`),
		regexp.MustCompile(`(?i)(?:ma)?\d{1,2}[-_]?bit|ma10p(?:_\d{3,4}p)?|hi10p|hi444pp|hdr10\+?|\d{2,3}(?:\.\d+)?fps|\d{3,4}p|\d+(?:\.\d+)?(?:mb|gb)`),
		regexp.MustCompile(`[\[\(【（][0-9A-Fa-f]{8}[\]\)】）]`),
		regexp.MustCompile(`(?:全|共)\s*\d+\s*[话話集回期季]`),
		regexp.MustCompile(`\d{1,2}月新番`),
	}

	specialFolderPattern = regexp.MustCompile(`(?i)^(?:specials?|sp|ova|oad|extras?|特别篇|特別篇|特典|番外篇?|season[\s._-]*0{1,2}|s0{1,2})$`)
	discFolderPattern    = regexp.MustCompile(`(?i)^(?:(?:cd|disc|disk|part|vol(?:ume)?|bdmv|stream)[\s._-]*\d{0,2}|video_ts|main|episodes?|正片|本篇)$`)

	bracketExtraNoiseTokens = map[string]struct{}{
		"web": {}, "dl": {}, "bd": {}, "raw": {}, "raws": {}, "sub": {}, "subs": {},
		"mp4": {}, "mkv": {}, "avi": {}, "ts": {}, "flv": {}, "mov": {}, "wmv": {}, "m4v": {},
		"ass": {}, "srt": {}, "hd": {}, "ma": {}, "10p": {}, "8p": {}, "v2": {}, "v3": {}, "v4": {},
		"baha": {}, "bahamut": {}, "viutv": {}, "nf": {}, "netflix": {}, "cr": {}, "crunchyroll": {},
		"amzn": {}, "amazon": {}, "dsnp": {}, "disney": {}, "atvp": {}, "hulu": {}, "hmax": {},
		"bilibili": {}, "bili": {}, "iqiyi": {}, "youku": {}, "tx": {}, "mgtv": {}, "abema": {},
		"at-x": {}, "bs11": {},
		"chs": {}, "cht": {}, "sc": {}, "tc": {}, "gb": {}, "big5": {}, "jp": {}, "jpn": {},
		"jap": {}, "chi": {}, "zho": {}, "zh": {}, "cn": {}, "tw": {}, "hk": {}, "eng": {}, "en": {},
		"jpsc": {}, "jptc": {}, "gb_mp4": {}, "big5_mp4": {}, "chs_jp": {}, "cht_jp": {},
		"简体": {}, "繁體": {}, "繁体": {}, "简中": {}, "繁中": {}, "简日": {}, "繁日": {},
		"简繁": {}, "双语": {}, "雙語": {}, "内封": {}, "內封": {}, "内嵌": {}, "內嵌": {},
		"外挂": {}, "外掛": {}, "字幕": {}, "无字": {}, "無字": {}, "生肉": {},
	}

	bracketNoisePhrases = []string{
		"简繁日内封字幕", "简日双语", "繁日双语", "简繁双语", "简繁内封", "简繁外挂",
		"双语字幕", "内封字幕", "外挂字幕", "内嵌字幕", "中文字幕", "中日双语",
		"简体中文", "繁体中文", "繁體中文", "无字幕", "無字幕",
	}

	fansubKeywords = []string{
		"字幕组", "字幕組", "字幕社", "压制", "壓制", "汉化", "漢化", "搬运", "搬運",
		"学园", "學園", "工作室", "奶茶屋", "幻樱", "幻櫻", "澄空", "动漫国", "動漫國",
		"漫游", "北宇治", "桜都", "櫻都", "樱都", "喵萌", "诸神", "諸神", "雪飘", "雪飄",
		"千夏", "极影", "極影", "轻之国度", "輕之國度", "诸神字幕", "天香", "风车", "風車",
		"fansub", "lolihouse", "sweetsub", "nekomoe", "kitauji", "skymoon", "subsplease", "erai-raws",
	}
	fansubWordPattern = regexp.MustCompile(`(?i)(?:^|[\s._\-&+])(?:raws|subs|fansub|studio|ripper|vcb|dmg|ani|lilith)(?:$|[\s._\-&+])`)

	genericContainers = map[string]struct{}{
		"video": {}, "videos": {}, "movie": {}, "movies": {}, "tv": {}, "tv shows": {},
		"series": {}, "anime": {}, "animes": {}, "ani": {}, "bangumi": {}, "bangumis": {},
		"animation": {}, "animations": {}, "cartoon": {}, "cartoons": {}, "drama": {}, "dramas": {},
		"collection": {}, "collections": {}, "media": {}, "download": {}, "downloads": {},
		"gdrive": {}, "onedrive": {}, "alist": {}, "openlist": {},
		"episode": {}, "episodes": {}, "sample": {}, "trailer": {}, "special": {}, "specials": {},
		"sp": {}, "ova": {}, "oad": {}, "extra": {}, "extras": {}, "main": {},
		"番剧": {}, "番劇": {}, "番剧库": {}, "番劇庫": {}, "动漫": {}, "動漫": {}, "动画": {}, "動畫": {}, "动画库": {}, "動畫庫": {},
		"电影": {}, "電影": {}, "电视剧": {}, "電視劇": {}, "剧集": {}, "劇集": {}, "影视": {}, "影視": {},
		"日剧": {}, "日劇": {}, "美剧": {}, "美劇": {}, "韩剧": {}, "韓劇": {}, "国产剧": {}, "國產劇": {},
		"视频": {}, "視頻": {}, "媒体": {}, "媒體": {}, "资源": {}, "資源": {}, "正片": {}, "本篇": {},
		"新番": {}, "合集": {}, "全集": {}, "完结": {}, "完結": {},
	}

	chineseDigits = map[rune]int{
		'零': 0, '〇': 0, '一': 1, '二': 2, '两': 2, '兩': 2, '三': 3, '四': 4,
		'五': 5, '六': 6, '七': 7, '八': 8, '九': 9,
	}
)

type bracketBlock struct {
	start int
	end   int
	inner string
}

type dirInfo struct {
	Title             string
	Queries           []string
	Season            *int
	IsSeasonOrSpecial bool
}

func ParseName(name, parentName string) parsedName {
	var ancestors []string
	if trimmed := strings.TrimSpace(parentName); trimmed != "" && trimmed != "/" && trimmed != "." {
		ancestors = []string{trimmed}
	}
	return parseMediaName(name, ancestors)
}

func ParseQuery(query string) parsedName {
	query = strings.TrimSpace(query)
	season, episode := parseExplicitSeasonEpisode(query)
	cleaned := normalizeQuery(stripExplicitEpisodeTags(query))
	var queries []string
	if cleaned != "" {
		queries = []string{cleaned}
	}
	return parsedName{
		Query:         cleaned,
		Queries:       queries,
		SeasonNumber:  season,
		EpisodeNumber: episode,
	}
}

func FormatEpisodeCode(season, episode *int) string {
	if season == nil || episode == nil {
		return ""
	}
	return fmt.Sprintf("S%02dE%02d", *season, *episode)
}

func extractAncestorDirs(reqPath, fallbackParent string) []string {
	cleaned := strings.ReplaceAll(strings.TrimSpace(reqPath), "\\", "/")
	if cleaned == "/@s" {
		cleaned = ""
	} else if strings.HasPrefix(cleaned, "/@s/") {
		rest := strings.TrimPrefix(cleaned, "/@s/")
		_, subPath, ok := strings.Cut(rest, "/")
		if !ok || strings.TrimSpace(subPath) == "" {
			cleaned = ""
		} else {
			cleaned = "/" + strings.TrimLeft(subPath, "/")
		}
	}

	var ancestors []string
	if cleaned != "" {
		dir := stdpath.Dir(cleaned)
		for len(ancestors) < maxAncestorDirs {
			if dir == "" || dir == "." || dir == "/" {
				break
			}
			base := strings.TrimSpace(stdpath.Base(dir))
			if base == "" || base == "." || base == "/" {
				break
			}
			ancestors = append(ancestors, base)
			nextDir := stdpath.Dir(dir)
			if nextDir == dir {
				break
			}
			dir = nextDir
		}
	}

	fallback := strings.TrimSpace(fallbackParent)
	if fallback != "" && fallback != "." && fallback != "/" {
		if len(ancestors) == 0 || !strings.EqualFold(fallback, ancestors[0]) {
			ancestors = append([]string{fallback}, ancestors...)
			if len(ancestors) > maxAncestorDirs {
				ancestors = ancestors[:maxAncestorDirs]
			}
		}
	}
	return ancestors
}

func parseMediaName(name string, ancestors []string) parsedName {
	name = strings.TrimSpace(name)
	if strings.Contains(name, "\\") || strings.HasPrefix(name, "/") {
		name = strings.ReplaceAll(name, "\\", "/")
		if idx := strings.LastIndex(name, "/"); idx >= 0 {
			name = name[idx+1:]
		}
	}
	name = strings.TrimSpace(unescapePercentSequences(name))
	ext := filepath.Ext(name)
	base := strings.TrimSpace(strings.TrimSuffix(name, ext))
	base = embyIDPattern.ReplaceAllString(base, "")

	var season, episode *int
	var fileQueries []string
	var episodeTitle string

	blocks := extractBracketBlocks(base)
	if len(blocks) > 0 && isAllBracketed(base, blocks) {
		season, episode, fileQueries, episodeTitle = parseAllBracketed(blocks)
	} else {
		season, episode, fileQueries, episodeTitle = parseMixedName(base)
	}

	folderSeason, folderQueries := resolveFolderContext(ancestors)
	if season == nil {
		season = folderSeason
	}

	queries := mergeQueries(fileQueries, folderQueries)
	primary := ""
	if len(queries) > 0 {
		primary = queries[0]
	}

	return parsedName{
		Query:         primary,
		Queries:       queries,
		EpisodeTitle:  episodeTitle,
		SeasonNumber:  season,
		EpisodeNumber: episode,
	}
}

func extractBracketBlocks(value string) []bracketBlock {
	matches := bracketBlockPattern.FindAllStringSubmatchIndex(value, -1)
	blocks := make([]bracketBlock, 0, len(matches))
	for _, m := range matches {
		inner := ""
		if m[2] >= 0 {
			inner = value[m[2]:m[3]]
		} else if m[4] >= 0 {
			inner = value[m[4]:m[5]]
		}
		blocks = append(blocks, bracketBlock{
			start: m[0],
			end:   m[1],
			inner: strings.TrimSpace(inner),
		})
	}
	return blocks
}

func isAllBracketed(base string, blocks []bracketBlock) bool {
	buf := []byte(base)
	for _, b := range blocks {
		for i := b.start; i < b.end; i++ {
			buf[i] = ' '
		}
	}
	outside := cleanQuery(string(buf))
	return isGenericQuery(outside)
}

func parseAllBracketed(blocks []bracketBlock) (*int, *int, []string, string) {
	var season, episode *int
	epBlockIdx := -1

	for i, b := range blocks {
		s, e, _, _, hasSpan := parseSeasonEpisodeWithSpan(b.inner)
		if !hasSpan && s == nil && e == nil {
			if n := parseBareBracketEpisode(b.inner); n != nil {
				e = n
			}
		}
		if season == nil && s != nil {
			season = s
		}
		if episode == nil && e != nil {
			episode = e
			epBlockIdx = i
		}
	}

	type candidateBlock struct {
		index int
		text  string
	}
	var beforeCandidates, afterCandidates []candidateBlock
	for i, b := range blocks {
		if i == epBlockIdx || isEpisodeOrSeasonOnlyBlock(b.inner) || isNoiseBracket(b.inner) || isFansubGroup(b.inner) {
			continue
		}
		item := candidateBlock{index: i, text: b.inner}
		if epBlockIdx < 0 || i < epBlockIdx {
			beforeCandidates = append(beforeCandidates, item)
		} else {
			afterCandidates = append(afterCandidates, item)
		}
	}

	var chosen []candidateBlock
	if len(beforeCandidates) > 0 {
		chosen = beforeCandidates
	} else {
		chosen = afterCandidates
	}

	var queries []string
	var episodeTitle string

	if len(chosen) >= 2 && epBlockIdx >= 0 && len(beforeCandidates) >= 2 {
		queries, episodeTitle = expandTitleVariants(chosen[1].text, false)
		if !strings.ContainsAny(chosen[0].text, "&×") && !isFansubGroup(chosen[0].text) {
			fb, _ := expandTitleVariants(chosen[0].text, false)
			queries = appendUniqueQueries(queries, fb)
		}
		for _, c := range chosen[2:] {
			fb, _ := expandTitleVariants(c.text, false)
			queries = appendUniqueQueries(queries, fb)
		}
	} else {
		for _, c := range chosen {
			q, ep := expandTitleVariants(c.text, false)
			queries = appendUniqueQueries(queries, q)
			if episodeTitle == "" && ep != "" {
				episodeTitle = ep
			}
		}
	}

	return season, episode, queries, episodeTitle
}

func stripAllBracketBlocks(value string) string {
	return bracketBlockPattern.ReplaceAllString(value, " ")
}

func parseMixedName(base string) (*int, *int, []string, string) {
	season, episode, epStart, epEnd, hasSpan := parseSeasonEpisodeWithSpan(base)
	if !hasSpan {
		queries, episodeTitle := extractSeriesCandidates(base, false)
		return season, episode, queries, episodeTitle
	}

	beforeRaw := base[:epStart]
	afterRaw := base[epEnd:]

	beforeOutside := cleanQuery(stripAllBracketBlocks(beforeRaw))
	if !isGenericQuery(beforeOutside) {
		queries, _ := extractSeriesCandidates(beforeRaw, false)
		episodeTitle := extractEpisodeTitle(afterRaw)
		return season, episode, queries, episodeTitle
	}

	// Prefix episode (or group-bracket + episode): e.g. [S01E05][北宇治字幕组] 葬送的芙莉莲 - 死者的幻影
	afterTrimmed := strings.TrimSpace(afterRaw)
	if afterTrimmed != "" {
		if !(strings.HasPrefix(afterTrimmed, "-") && !isGenericQuery(cleanQuery(beforeRaw))) {
			queries, episodeTitle := extractSeriesCandidates(afterRaw, true)
			if len(queries) > 0 {
				return season, episode, queries, episodeTitle
			}
		}
	}

	queries, _ := extractSeriesCandidates(beforeRaw, false)
	episodeTitle := extractEpisodeTitle(afterRaw)
	return season, episode, queries, episodeTitle
}

func extractSeriesCandidates(raw string, preferPrefixSplit bool) ([]string, string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, ""
	}
	trimmed, bracketTitle := stripLeadingBrackets(trimmed, true)
	if bracketTitle != "" {
		// e.g. [S01E05][葬送的芙莉莲] - 死者的幻影
		epTitle := extractEpisodeTitle(trimmed)
		queries, _ := expandTitleVariants(bracketTitle, preferPrefixSplit)
		return queries, epTitle
	}
	trimmed = stripLeadingAirdatePrefix(trimmed, true)

	stripped, hadNonNoiseTrailing := stripTrailingNoiseBrackets(trimmed)
	cutMain := truncateAtTechToken(stripped, true)

	var queries []string
	var episodeTitle string

	addFromSegment := func(seg string) {
		q, ep := expandTitleVariants(seg, preferPrefixSplit)
		queries = appendUniqueQueries(queries, q)
		if episodeTitle == "" && ep != "" {
			episodeTitle = ep
		}
	}

	addFromSegment(cutMain)
	if hadNonNoiseTrailing {
		withoutTrailing := trailingBracketPattern.ReplaceAllString(stripped, "")
		withoutTrailing = truncateAtTechToken(withoutTrailing, true)
		addFromSegment(withoutTrailing)
	}
	return queries, episodeTitle
}

func expandTitleVariants(segment string, preferPrefixSplit bool) ([]string, string) {
	segment = strings.TrimSpace(segment)
	if segment == "" {
		return nil, ""
	}

	parts := splitBilingual(segment)
	if len(parts) > 1 {
		var queries []string
		for _, part := range parts {
			q, _ := expandSingleTitle(part, preferPrefixSplit)
			queries = appendUniqueQueries(queries, q)
		}
		return queries, ""
	}
	return expandSingleTitle(segment, preferPrefixSplit)
}

func expandSingleTitle(segment string, preferPrefixSplit bool) ([]string, string) {
	segment = strings.TrimSpace(segment)
	if segment == "" {
		return nil, ""
	}

	// Handle parenthesized trailing year first (e.g. "千与千寻 (2001)")
	var queries []string
	if m := parenYearPattern.FindStringSubmatchIndex(segment); len(m) > 0 {
		noYear := strings.TrimSpace(segment[:m[0]])
		if noYearClean := cleanQuery(noYear); !isGenericQuery(noYearClean) {
			queries = appendUniqueQueries(queries, []string{noYearClean})
		}
	}

	// Handle spaced dash split: A - B
	if loc := spacedDashPattern.FindStringIndex(segment); loc != nil {
		leftRaw := strings.TrimSpace(segment[:loc[0]])
		rightRaw := strings.TrimSpace(segment[loc[1]:])
		leftClean := cleanQuery(leftRaw)
		rightClean := cleanQuery(rightRaw)
		fullClean := cleanQuery(leftRaw + " " + rightRaw)

		if leftClean != "" && rightClean != "" {
			if preferPrefixSplit && !isGenericQuery(leftClean) {
				queries = appendUniqueQueries(queries, []string{leftClean, fullClean})
				return queries, rightClean
			}
			queries = appendUniqueQueries(queries, []string{fullClean})
			if !isGenericQuery(leftClean) {
				queries = appendUniqueQueries(queries, []string{leftClean})
			}
			return queries, rightClean
		}
	}

	cleaned := cleanQuery(segment)
	if cleaned != "" {
		queries = appendUniqueQueries(queries, []string{cleaned})
	}

	// For bare trailing year like "Movie.2024.2160p", keep "Movie 2024" first and add "Movie" as fallback.
	if m := trailingYearPattern.FindStringSubmatchIndex(cleaned); len(m) > 0 {
		noYear := strings.TrimSpace(cleaned[:m[0]])
		if noYear != "" {
			if _, err := strconv.Atoi(noYear); err != nil {
				queries = appendUniqueQueries(queries, []string{noYear})
			}
		}
	}

	return queries, ""
}

func splitBilingual(value string) []string {
	parts := bilingualSepPattern.Split(value, -1)
	var out []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func stripLeadingBrackets(value string, allowUnknownGroup bool) (string, string) {
	rest := strings.TrimSpace(value)
	for len(rest) > 0 {
		loc := bracketBlockPattern.FindStringIndex(rest)
		if loc == nil || loc[0] != 0 {
			break
		}
		inner := strings.TrimSpace(rest[loc[0]:loc[1]])
		// Unwrap outer bracket runes
		_, firstSize := utf8.DecodeRuneInString(inner)
		_, lastSize := utf8.DecodeLastRuneInString(inner)
		innerContent := strings.TrimSpace(inner[firstSize : len(inner)-lastSize])
		after := strings.TrimSpace(rest[loc[1]:])

		if isFansubGroup(innerContent) || isNoiseBracket(innerContent) || isEpisodeOrSeasonOnlyBlock(innerContent) {
			rest = after
			continue
		}
		if allowUnknownGroup && after != "" {
			if strings.HasPrefix(after, "-") || strings.HasPrefix(after, "–") || strings.HasPrefix(after, "—") || strings.HasPrefix(after, "－") {
				return after, innerContent
			}
			rest = after
			continue
		}
		break
	}
	return rest, ""
}

func stripTrailingNoiseBrackets(value string) (string, bool) {
	rest := strings.TrimSpace(value)
	hadNonNoise := false
	for len(rest) > 0 {
		loc := trailingBracketPattern.FindStringIndex(rest)
		if loc == nil {
			break
		}
		block := strings.TrimSpace(rest[loc[0]:loc[1]])
		_, firstSize := utf8.DecodeRuneInString(block)
		_, lastSize := utf8.DecodeLastRuneInString(block)
		inner := strings.TrimSpace(block[firstSize : len(block)-lastSize])
		if isNoiseBracket(inner) || isEpisodeOrSeasonOnlyBlock(inner) {
			rest = strings.TrimSpace(rest[:loc[0]])
			continue
		}
		hadNonNoise = true
		break
	}
	return rest, hadNonNoise
}

func truncateAtTechToken(value string, requireNonEmptyPrefix bool) string {
	matches := techCutPattern.FindAllStringIndex(value, -1)
	for _, m := range matches {
		prefix := strings.TrimSpace(value[:m[0]])
		if requireNonEmptyPrefix && cleanQuery(prefix) == "" {
			continue
		}
		return prefix
	}
	return value
}

func extractEpisodeTitle(afterRaw string) string {
	trimmed := strings.TrimSpace(afterRaw)
	trimmed = strings.TrimLeft(trimmed, "-–—－._:： ")
	trimmed, _ = stripLeadingBrackets(trimmed, false)
	trimmed, _ = stripTrailingNoiseBrackets(trimmed)
	trimmed = truncateAtTechToken(trimmed, false)
	return cleanQuery(trimmed)
}

func resolveFolderContext(ancestors []string) (*int, []string) {
	if len(ancestors) == 0 {
		return nil, nil
	}
	var folderSeason *int
	for _, dir := range ancestors {
		info := parseDirInfo(dir)
		if folderSeason == nil && info.Season != nil {
			folderSeason = info.Season
		}
		if info.Title != "" && !info.IsSeasonOrSpecial {
			return folderSeason, info.Queries
		}
		if !info.IsSeasonOrSpecial {
			break
		}
	}
	return folderSeason, nil
}

func parseDirInfo(dir string) dirInfo {
	dir = unescapePercentSequences(strings.TrimSpace(dir))
	dir = embyIDPattern.ReplaceAllString(dir, "")
	if dir == "" {
		return dirInfo{}
	}

	stripped, _ := stripTrailingNoiseBrackets(dir)
	stripped = stripLeadingAirdatePrefix(stripped, false)
	stripped, _ = stripLeadingBrackets(stripped, false)
	stripped = stripLeadingAirdatePrefix(stripped, false)
	bare := strings.TrimSpace(stripped)

	if bare == "" {
		return dirInfo{}
	}
	if specialFolderPattern.MatchString(bare) {
		s := 0
		return dirInfo{Season: &s, IsSeasonOrSpecial: true}
	}
	if discFolderPattern.MatchString(bare) {
		return dirInfo{IsSeasonOrSpecial: true}
	}

	season := extractSeasonOnly(dir)
	cleanCandidate := stripExplicitSeasonTags(bare)
	cleanCandidate = packTagPattern.ReplaceAllString(cleanCandidate, " ")
	queries, _ := expandTitleVariants(cleanCandidate, false)

	var filtered []string
	for _, q := range queries {
		if !isGenericContainerDir(q) && !isGenericQuery(q) {
			filtered = append(filtered, q)
		}
	}

	if len(filtered) == 0 {
		return dirInfo{
			Season:            season,
			IsSeasonOrSpecial: season != nil,
		}
	}

	return dirInfo{
		Title:   filtered[0],
		Queries: filtered,
		Season:  season,
	}
}

// stripLeadingAirdatePrefix removes a leading airdate prefix (e.g. "2023-10_", "2023年10月 ")
// from folder or title segments. When keepIfEmpty is true, the original string is preserved if
// stripping would leave an empty result.
func stripLeadingAirdatePrefix(value string, keepIfEmpty bool) string {
	trimmed := strings.TrimSpace(value)
	loc := leadingAirdatePrefixPattern.FindStringIndex(trimmed)
	if loc == nil {
		return trimmed
	}
	rest := strings.TrimSpace(trimmed[loc[1]:])
	if rest == "" && keepIfEmpty {
		return trimmed
	}
	return rest
}

// unescapePercentSequences decodes valid UTF-8 percent-encoded byte runs (such as "%20" or
// "%E8%91%AC...") while leaving "+" and literal "%" sequences (e.g. "100%") intact.
func unescapePercentSequences(value string) string {
	if !strings.ContainsRune(value, '%') {
		return value
	}
	var out strings.Builder
	out.Grow(len(value))
	for i := 0; i < len(value); {
		if value[i] != '%' {
			out.WriteByte(value[i])
			i++
			continue
		}
		start := i
		var decoded []byte
		valid := true
		for i+2 < len(value) && value[i] == '%' {
			hi, ok1 := fromHexDigit(value[i+1])
			lo, ok2 := fromHexDigit(value[i+2])
			if !ok1 || !ok2 {
				break
			}
			b := (hi << 4) | lo
			if b < 0x20 || b == 0x7f {
				valid = false
			}
			decoded = append(decoded, b)
			i += 3
		}
		if len(decoded) > 0 && valid && utf8.Valid(decoded) {
			out.Write(decoded)
		} else {
			if i == start {
				out.WriteByte(value[i])
				i++
			} else {
				out.WriteString(value[start:i])
			}
		}
	}
	return out.String()
}

func fromHexDigit(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	case b >= 'A' && b <= 'F':
		return b - 'A' + 10, true
	default:
		return 0, false
	}
}

func mergeQueries(fileQueries, folderQueries []string) []string {
	hasValidFileQuery := false
	for _, q := range fileQueries {
		if !isGenericQuery(q) {
			hasValidFileQuery = true
			break
		}
	}
	if !hasValidFileQuery {
		return appendUniqueQueries(nil, folderQueries)
	}
	return appendUniqueQueries(fileQueries, folderQueries)
}

func appendUniqueQueries(dst []string, items []string) []string {
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		dup := false
		for _, existing := range dst {
			if strings.EqualFold(existing, item) {
				dup = true
				break
			}
		}
		if !dup {
			dst = append(dst, item)
		}
	}
	return dst
}

func parseExplicitSeasonEpisode(value string) (*int, *int) {
	if match := seasonEpisodePattern.FindStringSubmatch(value); len(match) > 0 {
		if match[1] != "" {
			return intPointer(match[1]), intPointer(match[2])
		}
		return intPointer(match[3]), intPointer(match[4])
	}

	season := extractSeasonOnly(value)
	if match := specialTagPattern.FindStringSubmatch(value); len(match) > 0 {
		s := 0
		return &s, intPointer(match[1])
	}
	if episode := extractChineseOrWordEpisode(value); episode != nil {
		return season, episode
	}
	if match := hashEpisodePattern.FindStringSubmatch(value); len(match) > 0 {
		return season, intPointer(match[1])
	}
	if episode, _, _, ok := findDashEpisode(value); ok {
		return season, episode
	}
	return season, nil
}

func parseSeasonEpisodeWithSpan(value string) (*int, *int, int, int, bool) {
	if m := seasonEpisodePattern.FindStringSubmatchIndex(value); len(m) > 0 {
		var season, episode *int
		if m[2] >= 0 {
			season = intPointer(value[m[2]:m[3]])
			episode = intPointer(value[m[4]:m[5]])
		} else {
			season = intPointer(value[m[6]:m[7]])
			episode = intPointer(value[m[8]:m[9]])
		}
		start, end := trimBoundarySpan(value, m[0], m[1])
		return season, episode, start, end, true
	}

	season := extractSeasonOnly(value)

	if m := chineseEpisodePattern.FindStringSubmatchIndex(value); len(m) > 0 {
		episode := chineseNumberPointer(value[m[2]:m[3]])
		if episode != nil {
			start, end := trimBoundarySpan(value, m[0], m[1])
			return season, episode, start, end, true
		}
	}
	if m := episodeWordPattern.FindStringSubmatchIndex(value); len(m) > 0 {
		episode := intPointer(value[m[2]:m[3]])
		start, end := trimBoundarySpan(value, m[0], m[1])
		return season, episode, start, end, true
	}
	if m := hashEpisodePattern.FindStringSubmatchIndex(value); len(m) > 0 {
		episode := intPointer(value[m[2]:m[3]])
		start, end := trimBoundarySpan(value, m[0], m[1])
		return season, episode, start, end, true
	}
	if m := specialTagPattern.FindStringSubmatchIndex(value); len(m) > 0 {
		s := 0
		episode := intPointer(value[m[2]:m[3]])
		start, end := trimBoundarySpan(value, m[0], m[1])
		return &s, episode, start, end, true
	}
	if episode, start, end, ok := findDashEpisode(value); ok {
		return season, episode, start, end, true
	}
	if episode, start, end, ok := findBracketEpisode(value); ok {
		return season, episode, start, end, true
	}

	masked := maskTechnicalTokens(value)
	matches := trailingEpisodePattern.FindAllStringSubmatchIndex(masked, -1)
	if len(matches) > 0 {
		last := matches[len(matches)-1]
		number := intPointer(masked[last[2]:last[3]])
		if number != nil && *number <= 199 {
			start, end := trimBoundarySpan(value, last[0], last[1])
			return season, number, start, end, true
		}
	}

	return season, nil, 0, 0, false
}

func extractSeasonOnly(value string) *int {
	if match := chineseSeasonPattern.FindStringSubmatch(value); len(match) > 0 {
		if season := chineseNumberPointer(match[1]); season != nil {
			return season
		}
	}
	if match := ordinalSeasonPattern.FindStringSubmatch(value); len(match) > 0 {
		if season := intPointer(match[1]); season != nil {
			return season
		}
	}
	if match := seasonWordPattern.FindStringSubmatch(value); len(match) > 0 {
		if match[1] != "" {
			return intPointer(match[1])
		}
		return intPointer(match[2])
	}
	return nil
}

func extractChineseOrWordEpisode(value string) *int {
	if match := chineseEpisodePattern.FindStringSubmatch(value); len(match) > 0 {
		if episode := chineseNumberPointer(match[1]); episode != nil {
			return episode
		}
	}
	if match := episodeWordPattern.FindStringSubmatch(value); len(match) > 0 {
		return intPointer(match[1])
	}
	return nil
}

func findDashEpisode(value string) (*int, int, int, bool) {
	for _, m := range dashEpisodePattern.FindAllStringSubmatchIndex(value, -1) {
		num := intPointer(value[m[2]:m[3]])
		if num == nil || *num > 1899 {
			continue
		}
		start, end := trimBoundarySpan(value, m[0], m[1])
		return num, start, end, true
	}
	return nil, 0, 0, false
}

func findBracketEpisode(value string) (*int, int, int, bool) {
	for _, m := range bracketEpisodePattern.FindAllStringSubmatchIndex(value, -1) {
		num := intPointer(value[m[2]:m[3]])
		if !isValidBracketEpisodeNumber(num) {
			continue
		}
		start, end := trimBoundarySpan(value, m[0], m[1])
		return num, start, end, true
	}
	return nil, 0, 0, false
}

func parseBareBracketEpisode(inner string) *int {
	inner = strings.TrimSpace(inner)
	m := regexp.MustCompile(`(?i)^(\d{1,4})(?:v\d)?$`).FindStringSubmatch(inner)
	if len(m) == 0 {
		return nil
	}
	num := intPointer(m[1])
	if !isValidBracketEpisodeNumber(num) {
		return nil
	}
	return num
}

func isValidBracketEpisodeNumber(num *int) bool {
	if num == nil || *num > 1899 {
		return false
	}
	switch *num {
	case 480, 720, 1080, 2160:
		return false
	}
	return true
}

func maskTechnicalTokens(value string) string {
	buf := []byte(value)
	for _, pattern := range maskPatterns {
		for _, loc := range pattern.FindAllIndex(buf, -1) {
			for i := loc[0]; i < loc[1]; i++ {
				buf[i] = ' '
			}
		}
	}
	return string(buf)
}

func trimBoundarySpan(s string, start, end int) (int, int) {
	if start >= end {
		return start, end
	}
	firstRune, firstSize := utf8.DecodeRuneInString(s[start:end])
	lastRune, lastSize := utf8.DecodeLastRuneInString(s[start:end])

	if isMatchingBracketPair(firstRune, lastRune) {
		return start, end
	}
	if isClosingBracket(firstRune) || isOpeningBracket(firstRune) {
		start += firstSize
	}
	if start < end {
		lastRune, lastSize = utf8.DecodeLastRuneInString(s[start:end])
		if isOpeningBracket(lastRune) || isClosingBracket(lastRune) {
			end -= lastSize
		}
	}
	return start, end
}

func isOpeningBracket(r rune) bool {
	return r == '[' || r == '(' || r == '【' || r == '（'
}

func isClosingBracket(r rune) bool {
	return r == ']' || r == ')' || r == '】' || r == '）'
}

func isMatchingBracketPair(open, close rune) bool {
	return (open == '[' && close == ']') ||
		(open == '(' && close == ')') ||
		(open == '【' && close == '】') ||
		(open == '（' && close == '）')
}

func stripPatternSpans(value string, pattern *regexp.Regexp) string {
	for {
		loc := pattern.FindStringIndex(value)
		if loc == nil {
			return value
		}
		start, end := trimBoundarySpan(value, loc[0], loc[1])
		if start >= end {
			return value
		}
		value = value[:start] + " " + value[end:]
	}
}

func stripExplicitSeasonTags(value string) string {
	value = chineseSeasonPattern.ReplaceAllString(value, " ")
	value = stripPatternSpans(value, ordinalSeasonPattern)
	value = stripPatternSpans(value, seasonWordPattern)
	return value
}

func stripExplicitEpisodeTags(value string) string {
	value = stripPatternSpans(value, seasonEpisodePattern)
	value = stripPatternSpans(value, specialTagPattern)
	value = stripExplicitSeasonTags(value)
	value = chineseEpisodePattern.ReplaceAllString(value, " ")
	value = stripPatternSpans(value, episodeWordPattern)
	value = stripPatternSpans(value, hashEpisodePattern)
	for {
		num, start, end, ok := findDashEpisode(value)
		if !ok || num == nil {
			break
		}
		value = value[:start] + " " + value[end:]
	}
	return value
}

func isEpisodeOrSeasonOnlyBlock(inner string) bool {
	if parseBareBracketEpisode(inner) != nil {
		return true
	}
	cleaned := stripExplicitEpisodeTags(inner)
	cleaned = strings.Trim(cleaned, " -_.[]()【】（）")
	return cleaned == ""
}

func isNoiseBracket(inner string) bool {
	inner = strings.TrimSpace(inner)
	if inner == "" {
		return true
	}
	if isHexCRC32(inner) || dateTokenPattern.MatchString(inner) || dimensionTokenPattern.MatchString(inner) {
		return true
	}
	if packTagPattern.MatchString(strings.TrimSpace(inner)) && strings.TrimSpace(packTagPattern.ReplaceAllString(inner, "")) == "" {
		return true
	}
	if airingTagPattern.MatchString(inner) {
		return true
	}
	for _, phrase := range bracketNoisePhrases {
		if strings.EqualFold(inner, phrase) {
			return true
		}
	}

	tokens := bracketSplitPattern.Split(inner, -1)
	count := 0
	for _, tok := range tokens {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		count++
		if !isBracketNoiseToken(tok) {
			return false
		}
	}
	return count > 0
}

func isBracketNoiseToken(tok string) bool {
	if noiseTokenPattern.MatchString(tok) || isHexCRC32(tok) || dateTokenPattern.MatchString(tok) {
		return true
	}
	if _, ok := bracketExtraNoiseTokens[strings.ToLower(tok)]; ok {
		return true
	}
	return false
}

func isHexCRC32(tok string) bool {
	if !crc32Pattern.MatchString(tok) {
		return false
	}
	for _, r := range tok {
		if r >= '0' && r <= '9' {
			return true
		}
	}
	return false
}

func isFansubGroup(inner string) bool {
	lower := strings.ToLower(strings.TrimSpace(inner))
	if lower == "" {
		return false
	}
	for _, kw := range fansubKeywords {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return fansubWordPattern.MatchString(lower)
}

func isGenericContainerDir(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" {
		return true
	}
	_, ok := genericContainers[lower]
	return ok
}

func cleanQuery(value string) string {
	value = embyIDPattern.ReplaceAllString(strings.TrimSpace(value), "")
	value = stripExplicitSeasonTags(value)
	value = packTagPattern.ReplaceAllString(value, " ")
	value = noisePhrasePattern.ReplaceAllString(value, " ")

	parts := strings.FieldsFunc(value, func(r rune) bool {
		return r == '.' || r == '_' || r == '-' || r == '–' || r == '—' || r == '－' ||
			r == '[' || r == ']' || r == '(' || r == ')' ||
			r == '【' || r == '】' || r == '（' || r == '）' ||
			unicode.IsSpace(r)
	})
	filtered := parts[:0]
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" || noiseTokenPattern.MatchString(part) {
			continue
		}
		filtered = append(filtered, part)
	}
	return normalizeQuery(strings.Join(filtered, " "))
}

func normalizeQuery(value string) string {
	value = embyIDPattern.ReplaceAllString(value, " ")
	value = strings.TrimSpace(value)
	value = strings.Trim(value, "-–—－_:[]()【】（） ")
	return strings.Join(strings.Fields(value), " ")
}

func isGenericQuery(query string) bool {
	if query == "" {
		return true
	}
	if _, err := strconv.Atoi(query); err == nil {
		return true
	}
	switch strings.ToLower(query) {
	case "video", "movie", "episode", "sample", "trailer", "special", "specials", "ova", "oad", "sp":
		return true
	default:
		return false
	}
}

func intPointer(value string) *int {
	number, err := strconv.Atoi(value)
	if err != nil {
		return nil
	}
	return &number
}

func chineseNumberPointer(value string) *int {
	if number, err := strconv.Atoi(value); err == nil {
		return &number
	}
	total := 0
	current := 0
	for _, r := range value {
		switch r {
		case '百':
			if current == 0 {
				current = 1
			}
			total += current * 100
			current = 0
		case '十':
			if current == 0 {
				current = 1
			}
			total += current * 10
			current = 0
		default:
			digit, ok := chineseDigits[r]
			if !ok {
				return nil
			}
			current = digit
		}
	}
	total += current
	if total == 0 {
		return nil
	}
	return &total
}
